package studio

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

//go:embed page.js
var pageJS string

const pageScale = 1.6 // the page sees 1600x900, which reads well in a 1080p video

// actor performs the steps of one scene on a stage. Probe, dry run and recording
// all use it, so what Claude tried is what gets recorded.
type actor struct {
	*stage
	p       *Project
	sc      Scene
	web     context.Context
	blocked chan string // main-page address refused by the host rule
	tmp     string      // terminal: control files
	onClick func(x, y int)
}

func (p *Project) open(s *stage, sc Scene) (a *actor, err error) {
	a = &actor{stage: s, p: p, sc: sc, blocked: make(chan string, 1), onClick: func(int, int) {}}
	switch sc.Kind {
	case "web":
		err = a.openWeb()
	case "terminal":
		err = a.openTerminal()
	case "desktop":
		err = a.openDesktop()
	default:
		err = fmt.Errorf("%s scenes are not recorded", sc.Kind)
	}
	if err != nil {
		a.done()
		return nil, fmt.Errorf("opening the %s scene: %w", sc.Kind, err)
	}
	return a, nil
}

func (a *actor) done() {
	if a.tmp != "" {
		os.RemoveAll(a.tmp)
	}
}

// ---- web

func chromeBin() (string, error) {
	for _, b := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(b); err == nil {
			return p, nil
		}
	}
	return "", errors.New("Chrome or Chromium is not installed")
}

func (p *Project) chromeArgs(extra ...string) []string {
	return append([]string{"--user-data-dir=" + p.cache("profile"), "--password-store=basic",
		"--no-first-run", "--no-default-browser-check", "--disable-session-crashed-bubble",
		// Stops the "Chrome is out of date" bubble, which takes the focus: a typed
		// space then presses its button and covers the app with a download page.
		"--disable-background-networking"}, extra...)
}

func (a *actor) openWeb() error {
	bin, err := chromeBin()
	if err != nil {
		return err
	}
	portFile := a.p.cache("profile", "DevToolsActivePort")
	os.Remove(portFile)
	c := exec.Command(bin, a.p.chromeArgs("--remote-debugging-port=0", "--ozone-platform=x11", "--kiosk",
		"--disable-features=Translate,MediaRouter", "--disable-notifications", "--window-position=0,0",
		// One pixel over, or rounding leaves a dark line at the edge.
		fmt.Sprintf("--window-size=%d,%d", int(stageW/pageScale)+1, int(stageH/pageScale)+1),
		fmt.Sprintf("--force-device-scale-factor=%g", pageScale), "about:blank")...)
	c.Env = a.env()
	if err := a.start(c); err != nil {
		return err
	}
	var port, wsPath string
	if err := a.poll(startLimit, func() bool {
		b, _ := os.ReadFile(portFile)
		port, wsPath, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
		return wsPath != ""
	}); err != nil {
		return errors.New("Chrome did not start")
	}
	var id string
	if err := a.poll(startLimit, func() bool {
		res, err := http.Get("http://127.0.0.1:" + port + "/json/list")
		if err != nil {
			return false
		}
		defer res.Body.Close()
		var tabs []struct{ ID, Type string }
		if json.NewDecoder(res.Body).Decode(&tabs) != nil {
			return false
		}
		for _, t := range tabs {
			if t.Type == "page" {
				id = t.ID
			}
		}
		return id != ""
	}); err != nil {
		return errors.New("Chrome has no page to control")
	}
	alloc, _ := remote.NewAllocator(a.ctx, "ws://127.0.0.1:"+port+wsPath)
	a.web, _ = chromedp.NewContext(alloc, chromedp.WithTargetID(target.ID(id)))

	if err := chromedp.Listen(a.web, func(ev any) {
		// The listener must not block, so replies go out from goroutines.
		switch ev := ev.(type) {
		case *fetch.EventRequestPaused:
			go func() {
				if string(ev.FrameID) == id && !a.p.Config.allowedHost(ev.Request.URL) {
					select {
					case a.blocked <- ev.Request.URL:
					default:
					}
					chromedp.Call(a.web, fetch.FailRequest, fetch.FailRequestParams{RequestID: ev.RequestID, ErrorReason: network.ErrorReasonBlockedByClient})
					return
				}
				chromedp.Call(a.web, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: ev.RequestID})
			}()
		case *page.EventJavascriptDialogOpening:
			go chromedp.Call(a.web, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: true})
		}
	}); err != nil {
		return err
	}
	if _, err := chromedp.Call(a.web, fetch.Enable, fetch.EnableParams{
		Patterns: []*fetch.RequestPattern{{URLPattern: "*", ResourceType: network.ResourceTypeDocument}}}); err != nil {
		return err
	}
	if _, err := chromedp.Call(a.web, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: pageJS}); err != nil {
		return err
	}
	return a.navigate(a.sc.URL)
}

func (a *actor) navigate(u string) error {
	ctx, cancel := context.WithTimeout(a.web, 45*time.Second)
	defer cancel()
	err := chromedp.Do(ctx, chromedp.Navigate(u))
	if b := a.wasBlocked(); b != nil {
		return b
	}
	if err != nil {
		return fmt.Errorf("loading %s: %w", u, err)
	}
	return sleep(a.ctx, 700*time.Millisecond) // first paint and web fonts
}

func (a *actor) wasBlocked() error {
	select {
	case u := <-a.blocked:
		return fmt.Errorf("the page tried to open %s, which is not on the project host or in hosts", u)
	default:
		return nil
	}
}

// locate waits until target is visible, still and uncovered, then returns its
// centre in stage pixels.
// ponytail: top document only; shadow DOM and iframes need CDP DOM queries.
func (a *actor) locate(t string, limit time.Duration) (x, y int, big bool, err error) {
	type found struct {
		X         float64 `json:"x"`
		Y         float64 `json:"y"`
		Missing   bool    `json:"missing"`
		Offscreen bool    `json:"offscreen"`
		Big       bool    `json:"big"`
		Covered   string  `json:"covered"`
		Error     string  `json:"error"`
	}
	var now found
	js, _ := json.Marshal(t)
	expr := fmt.Sprintf("window.__studio.find(%s, %t)", js, a.fast)
	err = a.poll(limit, func() bool {
		last := now
		var err error
		if now, err = chromedp.Run(a.web, chromedp.Evaluate[found](expr)); err != nil {
			now = found{Missing: true} // the page is still navigating
			return false
		}
		return now.Error != "" || (!now.Missing && !now.Offscreen && now.Covered == "" && now.X == last.X && now.Y == last.Y)
	})
	switch {
	case a.ctx.Err() != nil:
		return 0, 0, false, a.ctx.Err()
	case now.Error != "":
		return 0, 0, false, fmt.Errorf("%q is %s", t, now.Error)
	case err == nil:
		return int(now.X), int(now.Y), now.Big, nil
	}
	if b := a.wasBlocked(); b != nil {
		return 0, 0, false, b
	}
	if now.Covered != "" {
		return 0, 0, false, fmt.Errorf("%q is covered by %s", t, now.Covered)
	}
	if now.Missing {
		return 0, 0, false, fmt.Errorf("nothing visible matches %q", t)
	}
	return 0, 0, false, fmt.Errorf("%q never stopped moving on screen", t)
}

// outline describes the page for Claude.
func (a *actor) outline() (json.RawMessage, error) {
	b, err := chromedp.Run(a.web, chromedp.Evaluate[[]byte]("window.__studio.outline()"))
	return json.RawMessage(b), err
}

// ---- terminal

const promptRC = `PS1='\[\e[1;32m\]\w\[\e[0m\] \[\e[1;34m\]❯\[\e[0m\] '
PROMPT_COMMAND='echo $? >> /run/studio/prompts'
HISTFILE=/dev/null
alias ls='ls --color=auto' grep='grep --color=auto'
`

func (a *actor) home() (string, error) {
	h := a.p.cache("home")
	return h, os.MkdirAll(h, 0o755)
}

func (a *actor) openTerminal() error {
	if _, err := exec.LookPath("xterm"); err != nil {
		return errors.New("xterm is not installed")
	}
	home, err := a.home()
	if err != nil {
		return err
	}
	if a.tmp, err = os.MkdirTemp("", "video-studio-"); err != nil {
		return err
	}
	ctl := filepath.Join(a.tmp, "ctl")
	if err := os.Mkdir(ctl, 0o755); err != nil {
		return err
	}
	shell := sandbox(home, ctl, "", "bash", "--rcfile", "/run/studio/rc", "-i")
	launch := "#!/bin/sh\nexec script -qfec " + shellQuote(shellJoin(shell)) + " " + shellQuote(filepath.Join(a.tmp, "log")) + "\n"
	if err := errors.Join(os.WriteFile(filepath.Join(ctl, "rc"), []byte(promptRC), 0o644),
		os.WriteFile(filepath.Join(a.tmp, "launch"), []byte(launch), 0o755)); err != nil {
		return err
	}
	c := exec.Command("xterm", "-fa", "DejaVu Sans Mono", "-fs", "32", "-xrm", "*pointerMode: 3", "-bg", "#10141b", "-fg", "#e6edf3",
		"-cr", "#7aa2f7", "-b", "48", "+sb", "-geometry", "90x25+0+0", "-T", "studio", "-e", filepath.Join(a.tmp, "launch"))
	c.Env = append(a.env(), "LANG=C.UTF-8", "LC_ALL=C.UTF-8")
	if err := a.start(c); err != nil {
		return err
	}
	if err := a.poll(startLimit, func() bool { return len(a.prompts()) > 0 }); err != nil {
		return errors.New("the shell did not start: " + a.screenText())
	}
	if _, err := a.xdo("search", "--sync", "--name", "^studio$", "windowmove", "0", "0", "windowsize", itoa(stageW), itoa(stageH)); err != nil {
		return err
	}
	// The pointer gives the window focus; the corner keeps it out of the way.
	a.mx, a.my = stageW-2, stageH-2
	_, err = a.xdo("mousemove", itoa(a.mx), itoa(a.my))
	return errors.Join(err, sleep(a.ctx, 300*time.Millisecond))
}

// prompts returns the exit codes the shell has reported, one per prompt shown.
func (a *actor) prompts() []string {
	b, _ := os.ReadFile(filepath.Join(a.tmp, "ctl", "prompts"))
	return strings.Fields(string(b))
}

var ansiRE = regexp.MustCompile(`\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[\[(][0-9;?]*[A-Za-z]|\x1b[=>]|[\x00-\x08\x0b-\x1f]`)

func (a *actor) screenText() string {
	b, _ := os.ReadFile(filepath.Join(a.tmp, "log"))
	return tail(ansiRE.ReplaceAllString(string(b), ""), 3000)
}

func (a *actor) runCommand(text string) error {
	before := len(a.prompts())
	if err := errors.Join(a.typeText(text), sleep(a.ctx, 200*time.Millisecond), a.key("Return")); err != nil {
		return err
	}
	if err := a.poll(3*time.Minute, func() bool { return len(a.prompts()) > before }); err != nil {
		return fmt.Errorf("%q did not finish in 3 minutes; for long-running commands use type, key Return and wait", text)
	}
	if code := a.prompts()[before]; code != "0" {
		return fmt.Errorf("%q exited with code %s; the terminal shows:\n%s", text, code, tail(a.screenText(), 800))
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func shellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, s := range argv {
		q[i] = shellQuote(s)
	}
	return strings.Join(q, " ")
}

// ---- desktop

func (a *actor) windows() map[string]bool {
	out, _ := a.xdo("search", "--onlyvisible", "--name", ".")
	m := map[string]bool{}
	for _, id := range strings.Fields(out) {
		m[id] = true
	}
	return m
}

func (a *actor) openDesktop() error {
	home, err := a.home()
	if err != nil {
		return err
	}
	if a.tmp, err = os.MkdirTemp("", "video-studio-"); err != nil {
		return err
	}
	// Private folders keep the window manager away from your real desktop session.
	wm := exec.Command("dbus-run-session", "--", "xfwm4", "--compositor=off")
	wm.Env = append(a.env(), "HOME="+a.tmp, "XDG_CONFIG_HOME="+a.tmp, "XDG_CACHE_HOME="+a.tmp, "XDG_RUNTIME_DIR="+a.tmp, "GVFS_DISABLE_FUSE=1", "DBUS_SESSION_BUS_ADDRESS=")
	if err := a.start(wm); err != nil {
		return err
	}
	if err := a.poll(startLimit, func() bool {
		_, err := a.xdo("get_num_desktops")
		return err == nil
	}); err != nil {
		return errors.New("the window manager did not start")
	}
	before := a.windows()
	argv := sandbox(home, "", a.display, "dbus-run-session", "--", "sh", "-c", a.sc.Launch)
	app := exec.Command(argv[0], argv[1:]...)
	log, err := os.Create(filepath.Join(a.tmp, "app.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	app.Stdout, app.Stderr = log, log
	if err := a.start(app); err != nil {
		return err
	}
	win := ""
	if err := a.poll(startLimit, func() bool {
		for id := range a.windows() {
			if !before[id] {
				win = id
			}
		}
		return win != ""
	}); err != nil {
		out, _ := os.ReadFile(log.Name())
		return fmt.Errorf("%q opened no window; it printed:\n%s", a.sc.Launch, tail(string(out), 800))
	}
	if err := sleep(a.ctx, 1500*time.Millisecond); err != nil { // splash screens and first layout
		return err
	}
	if id, err := a.xdo("getactivewindow"); err == nil {
		win = id
	}
	a.fillScreen(win)
	return sleep(a.ctx, time.Second)
}

// fillScreen sizes a window so that it fills the stage together with its border.
// Fixed-size windows refuse, and that is fine.
func (a *actor) fillScreen(win string) {
	a.xdo("windowmove", "--sync", win, "0", "0")
	left, top := 0, 0 // xdotool counts the border twice in a window's position
	out, _ := a.xdo("getwindowgeometry", "--shell", win)
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch n, _ := strconv.Atoi(v); k {
		case "X":
			left = min(max(n/2, 0), 100)
		case "Y":
			top = min(max(n/2, 0), 100)
		}
	}
	a.xdo("windowsize", win, itoa(stageW-2*left), itoa(stageH-top-left))
	a.xdo("windowmove", win, "0", "0")
}

// ---- steps

func (a *actor) do(st Step) error {
	if msg := st.problem(a.sc.Kind, a.p.Config); msg != "" {
		return errors.New(msg)
	}
	switch st.Action {
	case "click", "double_click", "hover":
		return a.point(st)
	case "type":
		if st.Target != "" {
			if err := a.point(Step{Action: "click", Target: st.Target}); err != nil {
				return err
			}
		}
		return errors.Join(a.enter(st.Text), a.arrived(st.Text), a.settle())
	case "key":
		return errors.Join(a.key(st.Text), a.settle())
	case "run":
		return a.runCommand(st.Text)
	case "goto":
		return a.navigate(st.Text)
	case "scroll":
		if a.web == nil {
			return errors.Join(a.wheel(st.Y), a.settle())
		}
		if st.Target != "" {
			_, _, _, err := a.locate(st.Target, a.patience())
			return err
		}
		how := "smooth"
		if a.fast {
			how = "instant"
		}
		err := chromedp.Do(a.web, chromedp.Evaluate[chromedp.Void](fmt.Sprintf("window.scrollBy({top:%d,behavior:%q})", st.Y, how)))
		return errors.Join(err, sleep(a.ctx, 700*time.Millisecond))
	case "wait":
		return a.wait(st)
	}
	return fmt.Errorf("unknown action %q", st.Action)
}

// enter types text. In web pages, characters without a key go in through Chrome.
func (a *actor) enter(text string) error {
	if a.web == nil || isASCII(text) {
		return a.typeText(text)
	}
	for _, r := range text {
		var err error
		if c := string(r); isASCII(c) {
			err = a.typeText(c)
		} else {
			_, err = chromedp.Call(a.web, input.InsertText, input.InsertTextParams{Text: c})
		}
		if err == nil && !a.fast {
			err = sleep(a.ctx, 40*time.Millisecond)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// arrived waits until the focused field shows the typed text. Fields may reformat
// what they are given, so a different text is not an error.
func (a *actor) arrived(text string) error {
	if a.web == nil {
		return nil
	}
	js, _ := json.Marshal(text)
	expr := fmt.Sprintf(`(e => !e || (e.value ?? e.textContent).includes(%s))(document.activeElement)`, js)
	a.poll(2*time.Second, func() bool {
		ok, err := chromedp.Run(a.web, chromedp.Evaluate[bool](expr))
		return err == nil && ok
	})
	return a.ctx.Err()
}

func (a *actor) wait(st Step) error {
	if st.Target == "" {
		return sleep(a.ctx, time.Duration(st.Seconds*float64(time.Second)))
	}
	limit := 20 * time.Second
	if st.Seconds > 0 {
		limit = time.Duration(st.Seconds * float64(time.Second))
	}
	if a.web != nil {
		_, _, _, err := a.locate(st.Target, limit)
		return err
	}
	if err := a.poll(limit, func() bool { return strings.Contains(a.screenText(), st.Target) }); err != nil {
		return fmt.Errorf("the terminal never showed %q; it shows:\n%s", st.Target, tail(a.screenText(), 800))
	}
	return nil
}

func (a *actor) point(st Step) error {
	x, y, big := st.X*gridScale, st.Y*gridScale, true
	if a.web != nil {
		var err error
		if x, y, big, err = a.locate(st.Target, a.patience()); err != nil {
			return err
		}
	}
	if err := a.move(x, y); err != nil {
		return err
	}
	if st.Action != "hover" {
		// The camera follows clicks on small targets. On large ones, and in desktop
		// apps, the result often appears elsewhere, so the whole screen stays in view.
		if !big {
			a.onClick(x, y)
		}
		n := 1
		if st.Action == "double_click" {
			n = 2
		}
		if err := a.click(n); err != nil {
			return err
		}
	}
	return a.settle()
}

// patience is how long to look for a target. Dry runs are stricter than recordings.
func (a *actor) patience() time.Duration {
	if a.fast {
		return 6 * time.Second
	}
	return 10 * time.Second
}

func (a *actor) settle() error {
	if err := sleep(a.ctx, 300*time.Millisecond); err != nil {
		return err
	}
	return a.wasBlocked()
}

func (a *actor) poll(limit time.Duration, ok func() bool) error {
	for end := time.Now().Add(limit); time.Now().Before(end); {
		if ok() {
			return nil
		}
		if err := sleep(a.ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("timed out after " + strconv.Itoa(int(limit.Seconds())) + " s")
}

func (a *actor) beat(b Beat) error {
	for i, st := range b.Do {
		if err := a.do(st); err != nil {
			return fmt.Errorf("action %d (%s): %w", i+1, st.Action, err)
		}
	}
	return nil
}
