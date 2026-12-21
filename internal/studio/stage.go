package studio

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The stage is a virtual display that every recorded scene runs on.
// 2560x1440 is the largest size that kept 30 fps on a busy 12-core laptop; 4K did not.
const (
	stageW, stageH = 2560, 1440
	outW, outH     = 1920, 1080
	fps            = 30
	gridScale      = stageW / gridW
)

// startLimit is how long a program may take to start. Checks return as soon as it
// is ready, so this only matters on a very busy computer.
const startLimit = 45 * time.Second

type stage struct {
	ctx     context.Context
	display string // ":7"
	fast    bool   // dry runs skip the cosmetic mouse and typing delays
	mx, my  int
	procs   []*exec.Cmd
	cap     *exec.Cmd
	capIn   io.WriteCloser
	capErr  *lockedTail
}

func newStage(ctx context.Context, fast bool) (*stage, error) {
	s := &stage{ctx: ctx, fast: fast, mx: stageW / 2, my: stageH / 2}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	x := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", fmt.Sprintf("%dx%dx24", stageW, stageH), "-nolisten", "tcp")
	x.ExtraFiles = []*os.File{w}
	err = s.start(x)
	w.Close()
	if err != nil {
		return nil, err
	}
	r.SetReadDeadline(time.Now().Add(startLimit))
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		s.close()
		return nil, fmt.Errorf("virtual display did not start: %w", err)
	}
	s.display = ":" + strings.TrimSpace(line)
	if _, err := s.xdo("mousemove", itoa(s.mx), itoa(s.my)); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// start runs cmd in its own process group, so close can stop everything it spawned.
func (s *stage) start(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.procs = append(s.procs, cmd)
	return nil
}

func (s *stage) close() {
	for i := len(s.procs) - 1; i >= 0; i-- {
		s.kill(s.procs[i])
	}
	s.procs = nil
}

// kill asks a process group to exit, then forces it. Chrome needs the polite
// signal to save its cookies.
func (s *stage) kill(cmd *exec.Cmd) {
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-done
}

// env is the host environment for stage programs, without our API keys.
func (s *stage) env() []string {
	return append(cleanEnv(), "DISPLAY="+s.display, "XCURSOR_SIZE=64", "XCURSOR_THEME=Adwaita", "GTK_A11Y=none",
		// Keys must not take a detour through your desktop's input method: they arrive late.
		"XMODIFIERS=@im=none", "GTK_IM_MODULE=gtk-im-context-simple", "QT_IM_MODULE=simple", "QT_IM_MODULES=")
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "ELEVENLABS_API_KEY", "HF_API_KEY_ID", "HF_API_KEY_SECRET", "WAYLAND_DISPLAY", "DISPLAY":
		default:
			env = append(env, kv)
		}
	}
	return env
}

func (s *stage) command(name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(s.ctx, name, args...)
	c.Env = s.env()
	return c
}

func (s *stage) xdo(args ...string) (string, error) {
	out, err := s.command("xdotool", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("xdotool %s: %w: %s", args[0], err, tail(string(out), 300))
	}
	return strings.TrimSpace(string(out)), nil
}

// move glides the pointer to stage pixels x, y.
func (s *stage) move(x, y int) error {
	x, y = min(max(x, 0), stageW-1), min(max(y, 0), stageH-1)
	dx, dy := float64(x-s.mx), float64(y-s.my)
	args := []string{}
	if d := math.Hypot(dx, dy); !s.fast && d > 2 {
		n := int(math.Min(0.25+d/2500, 0.9) * 60)
		for i := 1; i < n; i++ {
			e := smooth(float64(i) / float64(n))
			args = append(args, "mousemove", itoa(s.mx+int(dx*e)), itoa(s.my+int(dy*e)), "sleep", "0.0155")
		}
	}
	s.mx, s.my = x, y
	_, err := s.xdo(append(args, "mousemove", itoa(x), itoa(y))...)
	return err
}

func (s *stage) click(n int) error {
	if !s.fast {
		if err := sleep(s.ctx, 120*time.Millisecond); err != nil {
			return err
		}
	}
	_, err := s.xdo("click", "--repeat", itoa(n), "--delay", "80", "1")
	return err
}

// typeText types one run of text. xdotool remaps the keyboard for every character
// it has no key for, and programs need time to notice, so those are typed slowly.
func (s *stage) typeText(text string) error {
	delay := "45"
	if s.fast {
		delay = "8"
	}
	if !isASCII(text) {
		delay = "120"
	}
	c := s.command("xdotool", "type", "--delay", delay, "--file", "-")
	c.Stdin = strings.NewReader(text)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("typing: %w: %s", err, tail(string(out), 300))
	}
	return nil
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > 126 })
}

var keyRE = regexp.MustCompile(`^[A-Za-z0-9_]+(\+[A-Za-z0-9_]+)*$`)

func (s *stage) key(k string) error {
	if !keyRE.MatchString(k) {
		return fmt.Errorf("key %q is not valid; use names like Return, Escape or ctrl+s", k)
	}
	if k == "Enter" {
		k = "Return"
	}
	_, err := s.xdo("key", k)
	return err
}

// wheel turns the mouse wheel; positive is down. One notch is about 100 px.
func (s *stage) wheel(px int) error {
	button, n := "5", px/100
	if px < 0 {
		button, n = "4", -px/100
	}
	_, err := s.xdo("click", "--repeat", itoa(min(max(n, 1), 100)), "--delay", "40", button)
	return err
}

func (s *stage) grab() []string {
	return []string{"-hide_banner", "-y", "-f", "x11grab", "-framerate", itoa(fps),
		"-video_size", fmt.Sprintf("%dx%d", stageW, stageH), "-draw_mouse", "1", "-i", s.display}
}

// shot saves a screenshot whose pixels match storyboard coordinates.
func (s *stage) shot(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	c := s.command("ffmpeg", append(s.grab(), "-frames:v", "1", "-vf", fmt.Sprintf("scale=%d:%d", gridW, gridH), path)...)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("screenshot: %w: %s", err, tail(string(out), 400))
	}
	return nil
}

// startCapture begins recording and returns the wall-clock time of the first frame.
// x11grab stamps frames with that clock, which is what keeps narration in sync.
func (s *stage) startCapture(path string) (time.Time, error) {
	c := s.command("ffmpeg", append(s.grab(), "-c:v", "libx264", "-preset", "ultrafast", "-crf", "16",
		"-vf", "scale=out_color_matrix=bt709:out_range=tv,format=yuv420p", path)...)
	s.capErr = &lockedTail{first: make(chan float64, 1)}
	c.Stderr = s.capErr
	in, err := c.StdinPipe()
	if err != nil {
		return time.Time{}, err
	}
	if err := c.Start(); err != nil {
		return time.Time{}, err
	}
	s.cap, s.capIn = c, in
	select {
	case t := <-s.capErr.first:
		sec, frac := math.Modf(t)
		return time.Unix(int64(sec), int64(frac*1e9)), nil
	case <-time.After(startLimit):
	case <-s.ctx.Done():
	}
	s.stopCapture()
	return time.Time{}, errors.New("screen capture did not start: " + s.capErr.String())
}

func (s *stage) stopCapture() error {
	if s.cap == nil {
		return nil
	}
	c := s.cap
	s.cap = nil
	io.WriteString(s.capIn, "q")
	s.capIn.Close()
	t := time.AfterFunc(30*time.Second, func() { c.Process.Kill() })
	defer t.Stop()
	if err := c.Wait(); err != nil {
		return fmt.Errorf("screen capture: %w: %s", err, s.capErr.String())
	}
	return nil
}

// lockedTail keeps ffmpeg's log and reports the "start:" time of its input.
type lockedTail struct {
	buf   strings.Builder
	first chan float64
	sent  bool
}

var startRE = regexp.MustCompile(`start: ([0-9]+\.[0-9]+)`)

func (l *lockedTail) Write(b []byte) (int, error) {
	if l.buf.Len() < 64<<10 {
		l.buf.Write(b)
	}
	if !l.sent {
		if m := startRE.FindStringSubmatch(l.buf.String()); m != nil {
			t, _ := strconv.ParseFloat(m[1], 64)
			l.first <- t
			l.sent = true
		}
	}
	return len(b), nil
}

func (l *lockedTail) String() string { return tail(l.buf.String(), 600) }

// sandbox wraps a command written by Claude. It sees system programs read-only
// and home as its only writable folder. Your files, message bus, sockets and
// environment (which holds the API keys) are hidden. The network stays on.
func sandbox(home, ctl, display string, argv ...string) []string {
	a := []string{"bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc"}
	for _, d := range []string{"/home", "/root", "/tmp", "/run", "/mnt", "/media", "/srv", "/var/tmp"} {
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() {
			a = append(a, "--tmpfs", d)
		}
	}
	// DNS settings often live under /run.
	if real, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && strings.HasPrefix(real, "/run/") {
		a = append(a, "--ro-bind", real, real)
	}
	a = append(a, "--bind", home, "/home/demo", "--chdir", "/home/demo",
		"--unshare-pid", "--unshare-ipc", "--die-with-parent", "--clearenv",
		"--setenv", "HOME", "/home/demo", "--setenv", "USER", "demo", "--setenv", "LANG", "C.UTF-8",
		"--setenv", "PATH", "/home/demo/.local/bin:/usr/local/bin:/usr/bin:/bin:/usr/games",
		"--setenv", "TERM", "xterm-256color", "--setenv", "XDG_RUNTIME_DIR", "/tmp")
	if ctl != "" {
		a = append(a, "--bind", ctl, "/run/studio")
	}
	if display != "" {
		// Desktop portals cannot work in here, and apps wait up to 25 s for them.
		// An empty service file makes the message bus refuse at once.
		if svc := "/usr/share/dbus-1/services/org.freedesktop.portal.Desktop.service"; exists(svc) {
			a = append(a, "--ro-bind", "/dev/null", svc)
		}
		a = append(a, "--setenv", "GTK_USE_PORTAL", "0", "--setenv", "GIO_USE_VFS", "local", "--setenv", "NO_AT_BRIDGE", "1", "--setenv", "GTK_A11Y", "none",
			// There is no GPU in here, and GTK 4 shows a black window without this.
			"--setenv", "GSK_RENDERER", "cairo", "--setenv", "LIBGL_ALWAYS_SOFTWARE", "1")
		sock := "/tmp/.X11-unix/X" + strings.TrimPrefix(display, ":")
		a = append(a, "--ro-bind", sock, sock, "--setenv", "DISPLAY", display,
			"--setenv", "XCURSOR_SIZE", "64", "--setenv", "XCURSOR_THEME", "Adwaita",
			"--setenv", "GDK_BACKEND", "x11", "--setenv", "GDK_SCALE", "2",
			"--setenv", "QT_QPA_PLATFORM", "xcb", "--setenv", "QT_SCALE_FACTOR", "1.6")
	}
	return append(append(a, "--"), argv...)
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func itoa(i int) string { return strconv.Itoa(i) }

func smooth(t float64) float64 { return t * t * (3 - 2*t) }
