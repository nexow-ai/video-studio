package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexow-ai/video-studio/internal/studio"
	"github.com/nexow-ai/video-studio/internal/web"
)

// These tests use the real virtual display, Chrome, xterm and ffmpeg. Claude,
// ElevenLabs and Higgsfield are local stand-ins, so nothing is spent.

// Claude runs this program as "video-studio probe". In tests that is the test binary.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "video-studio" {
		main()
		return
	}
	os.Exit(m.Run())
}

const appHTML = `<!doctype html><meta charset=utf-8><title>Acme</title><style>body{font:18px sans-serif;margin:40px}</style>
<h1>Projects</h1><button id=new>New project</button><div id=list></div>
<dialog id=d><input name=project placeholder="Project name"><button id=ok>Create</button></dialog>
<script>const $=i=>document.getElementById(i);$('new').onclick=()=>$('d').showModal();
$('ok').onclick=()=>{const v=document.querySelector('input').value;fetch('/created?name='+encodeURIComponent(v));
const c=document.createElement('p');c.textContent=v;$('list').append(c);$('d').close()}</script>`

type fakes struct {
	*httptest.Server
	t       *testing.T
	dir     string
	mu      sync.Mutex
	calls   map[string]int
	created []string // project names the app received
	wan     []int    // presenter durations requested
	stall   bool     // keep clips unfinished
}

func (f *fakes) count(k string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls[k] }

func (f *fakes) paid() int {
	return f.count("tts") + f.count("image") + f.count("clip") + f.count("wan") + f.count("aurora")
}

func (f *fakes) media(name string, args ...string) []byte {
	path := filepath.Join(f.dir, name)
	if out, err := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-y"}, args...), path)...).CombinedOutput(); err != nil {
		f.t.Errorf("fake media: %v %s", err, out)
	}
	b, _ := os.ReadFile(path)
	return b
}

func newFakes(t *testing.T) *fakes {
	f := &fakes{t: t, dir: t.TempDir(), calls: map[string]int{}}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	hit := func(k string) int { f.mu.Lock(); defer f.mu.Unlock(); f.calls[k]++; return f.calls[k] }
	read := func(r *http.Request) (m map[string]any) { json.NewDecoder(r.Body).Decode(&m); return }

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, appHTML)
	})
	mux.HandleFunc("GET /created", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.created = append(f.created, r.FormValue("name"))
	})
	mux.HandleFunc("POST /v1/text-to-speech/{voice}/with-timestamps", func(w http.ResponseWriter, r *http.Request) {
		n, text := hit("tts"), read(r)["text"].(string)
		if r.Header.Get("xi-api-key") != "eleven" {
			w.WriteHeader(401)
			return
		}
		per := 1.0 / 30
		var chars []string
		var from, to []float64
		for i, c := range []rune(text) {
			chars, from, to = append(chars, string(c)), append(from, float64(i)*per), append(to, float64(i+1)*per)
		}
		mp3 := f.media(fmt.Sprintf("v%d.mp3", n), "-f", "lavfi", "-i", fmt.Sprintf("sine=440:d=%f", float64(len(chars))*per))
		reply(w, map[string]any{"audio_base64": base64.StdEncoding.EncodeToString(mp3),
			"alignment": map[string]any{"characters": chars, "character_start_times_seconds": from, "character_end_times_seconds": to}})
	})
	mux.HandleFunc("POST /v1/flows/video", func(w http.ResponseWriter, r *http.Request) {
		hit("aurora")
		b := read(r)
		if b["model_id"] != "creatify-aurora-2" || b["audio"].(map[string]any)["type"] != "inline_base64" {
			w.WriteHeader(422)
			return
		}
		reply(w, map[string]any{"id": "gen1", "status": "pending"})
	})
	mux.HandleFunc("GET /v1/flows/video/gen1", func(w http.ResponseWriter, r *http.Request) {
		if hit("aurora-status") == 1 {
			reply(w, map[string]any{"id": "gen1", "status": "generating"})
			return
		}
		reply(w, map[string]any{"id": "gen1", "status": "completed", "content_url": f.URL + "/files/3.mp4"})
	})
	mux.HandleFunc("POST /estimate/", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]any{"usd": "0.50"}) })
	mux.HandleFunc("POST /files/generate-upload-url", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"public_url": f.URL + "/public", "upload_url": f.URL + "/put", "upload_headers": map[string]string{"X-Test": "1"}})
	})
	mux.HandleFunc("PUT /put", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			f.t.Error("credentials were sent to file storage")
		}
	})
	submit := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Key id:secret" || r.Header.Get("Idempotency-Key") == "" {
				w.WriteHeader(401)
				return
			}
			b := read(r)
			d, _ := b["duration"].(float64)
			hit(kind)
			if kind == "wan" {
				f.mu.Lock()
				f.wan = append(f.wan, int(d))
				f.mu.Unlock()
			}
			reply(w, map[string]any{"status": "queued", "status_url": fmt.Sprintf("%s/requests/%s-%d/status", f.URL, kind, int(d))})
		}
	}
	mux.HandleFunc("POST /higgsfield-ai/soul/v2/standard", submit("image"))
	mux.HandleFunc("POST /kling-video/v4.5-preview/image-to-video", submit("clip"))
	mux.HandleFunc("POST /wan/v2.7/image-to-video", submit("wan"))
	mux.HandleFunc("GET /requests/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		f.mu.Lock()
		stalled := f.stall && strings.HasPrefix(id, "clip")
		f.mu.Unlock()
		if hit("poll-"+id) == 1 || stalled {
			reply(w, map[string]any{"status": "in_progress"})
			return
		}
		kind, d, _ := strings.Cut(id, "-")
		if kind == "image" {
			reply(w, map[string]any{"status": "completed", "images": []any{map[string]any{"url": f.URL + "/files/still.png"}}})
			return
		}
		reply(w, map[string]any{"status": "completed", "video": map[string]any{"url": f.URL + "/files/" + d + ".mp4"}})
	})
	mux.HandleFunc("GET /files/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name == "still.png" {
			w.Write(f.media(name, "-f", "lavfi", "-i", "color=teal:s=640x360", "-frames:v", "1"))
			return
		}
		d, _ := strconv.Atoi(strings.TrimSuffix(name, ".mp4"))
		w.Write(f.media(name, "-f", "lavfi", "-i", fmt.Sprintf("testsrc=s=640x360:r=24:d=%d", d), "-pix_fmt", "yuv420p"))
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// claude writes a stand-in that gives one prepared answer per call.
func (f *fakes) claude(answers ...any) string {
	for i, a := range answers {
		b, _ := json.Marshal(map[string]any{"session_id": "s1", "total_cost_usd": 0.1, "structured_output": a})
		os.WriteFile(filepath.Join(f.dir, fmt.Sprintf("answer%d", i+1)), b, 0o644)
	}
	bin := filepath.Join(f.dir, "claude")
	os.WriteFile(bin, []byte("#!/bin/sh\ncd "+f.dir+"\necho x >> calls\ncat > prompt$(wc -l < calls)\ncat answer$(wc -l < calls)\n"), 0o755)
	return bin
}

func (f *fakes) project(c studio.Config) (*studio.Project, *[]studio.Event) {
	f.t.Helper()
	c.Brief, c.URL, c.VoiceID = "Show how to create a project", f.URL, "v"
	root := f.t.TempDir()
	if k := os.Getenv("KEEP"); k != "" { // keep the videos, to look at them
		root = filepath.Join(k, f.t.Name())
	}
	p, err := studio.Create(filepath.Join(root, "demo"), c)
	if err != nil {
		f.t.Fatal(err)
	}
	p.API = f.api()
	events, start := &[]studio.Event{}, time.Now()
	p.Emit = func(e studio.Event) {
		*events = append(*events, e)
		f.t.Logf("%5.1fs %-8s %-9s %s", time.Since(start).Seconds(), e.Stage, e.Scene, e.Message)
	}
	return p, events
}

func (f *fakes) api() studio.API {
	return studio.API{ElevenURL: f.URL, ElevenKey: "eleven", HiggsURL: f.URL, HiggsKey: "id:secret", Poll: 20 * time.Millisecond}
}

func probe(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", append([]string{"-v", "error", "-of", "csv=p=0"}, args...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func seconds(t *testing.T, path string) float64 {
	d, _ := strconv.ParseFloat(probe(t, "-show_entries", "format=duration", path), 64)
	return d
}

func webScene(url, field string) studio.Scene {
	return studio.Scene{ID: "create", Kind: "web", URL: url, Title: "It's 100% easy: go", Beats: []studio.Beat{
		{Say: "This is the projects page. Click New project.", Do: []studio.Step{{Action: "click", Target: "text=New project"}}},
		{Say: "Name it, then create it.", Do: []studio.Step{{Action: "type", Target: field, Text: "Café 1"}, {Action: "click", Target: "text=Create"}}},
	}}
}

func TestMakeRepairsAndRenders(t *testing.T) {
	t.Parallel()
	f := newFakes(t)
	p, events := f.project(studio.Config{Reset: "echo reset >> resets"})
	board := func(field string) studio.Storyboard {
		return studio.Storyboard{Title: "Demo", Scenes: []studio.Scene{
			{ID: "intro", Kind: "clip", Prompt: "A desk at sunrise", Title: "Acme", Beats: []studio.Beat{{Say: "Meet Acme."}}},
			webScene(f.URL, field)}}
	}
	p.API.Claude = f.claude(board("input[name=wrong]"),
		map[string]any{"approved": false, "storyboard": board("input[name=project]")},
		map[string]any{"approved": true})
	ctx := context.Background()
	if err := p.Make(ctx); err != nil {
		t.Fatal(err)
	}

	report, _ := os.ReadFile(filepath.Join(f.dir, "prompt2"))
	if !strings.Contains(string(report), `nothing visible matches \"input[name=wrong]\"`) {
		t.Errorf("the repair prompt does not name the broken selector:\n%s", report)
	}
	if got := fmt.Sprint(f.created); got != "[Café 1 Café 1]" { // one dry run, one recording
		t.Errorf("the app received %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(p.Dir, "resets")); strings.Count(string(b), "reset") != 3 {
		t.Errorf("reset ran %d times, want 3", strings.Count(string(b), "reset"))
	}
	video := filepath.Join(p.Dir, "out", "video.mp4")
	if got := probe(t, "-show_entries", "stream=codec_name,width,height", video); got != "h264,1920,1080\naac" {
		t.Errorf("streams: %s", got)
	}
	sb, _ := p.Storyboard()
	sum := 0.0
	for _, s := range sb.Scenes {
		sum += seconds(t, filepath.Join(p.Dir, "out", "scenes", s.ID+".mp4"))
	}
	if d := seconds(t, video); d < sum-0.2 || d > sum+0.2 {
		t.Errorf("the video lasts %.2f s, its scenes %.2f s", d, sum)
	}
	if b, _ := os.ReadFile(filepath.Join(p.Dir, "out", "video.srt")); !strings.Contains(string(b), "Click New project.") {
		t.Errorf("captions: %s", b)
	}
	checkSync(t, p.Dir)

	// Nothing changed, so nothing is paid for or recorded again.
	paid := f.paid()
	*events = nil
	if err := p.Render(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if f.paid() != paid {
		t.Errorf("rendering again made %d paid calls", f.paid()-paid)
	}

	// Editing one beat redoes that scene only.
	sb.Scenes[1].Beats[0].Say = "Here are your projects. Click New project."
	if err := p.SaveStoryboard(sb); err != nil {
		t.Fatal(err)
	}
	*events = nil
	if err := p.Render(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if f.paid() != paid+1 {
		t.Errorf("editing one beat made %d paid calls, want 1", f.paid()-paid)
	}
	for _, e := range *events {
		if (e.Stage == "record" || e.Stage == "compose") && e.Scene != "create" {
			t.Errorf("scene %s was redone: %s", e.Scene, e.Message)
		}
	}
}

// checkSync compares when narration is heard with when the beat was performed.
func checkSync(t *testing.T, dir string) {
	t.Helper()
	takes, _ := filepath.Glob(filepath.Join(dir, ".cache", "takes", "*", "take.json"))
	for _, path := range takes {
		var k struct {
			Starts []float64
			Clicks []any
		}
		b, _ := os.ReadFile(path)
		json.Unmarshal(b, &k)
		if len(k.Clicks) == 0 {
			continue
		}
		out, _ := exec.Command("ffmpeg", "-i", filepath.Join(dir, "out", "scenes", "create.mp4"), "-af", "silencedetect=n=-40dB:d=0.2", "-f", "null", "-").CombinedOutput()
		_, after, ok := strings.Cut(string(out), "silence_end: ")
		heard, _ := strconv.ParseFloat(strings.Fields(after + " x")[0], 64)
		if diff := heard - k.Starts[0]; !ok || diff < -0.08 || diff > 0.08 {
			t.Errorf("narration is heard at %.3f s, its beat started at %.3f s", heard, k.Starts[0])
		}
	}
}

func TestTerminalAndDesktop(t *testing.T) {
	t.Parallel()
	var scenes []studio.Scene
	if _, err := exec.LookPath("xterm"); err != nil {
		t.Log("xterm is not installed: terminal scenes are NOT tested")
	} else {
		scenes = append(scenes, studio.Scene{ID: "shell", Kind: "terminal", Title: "In the terminal", Beats: []studio.Beat{
			{Say: "Run a command.", Do: []studio.Step{{Action: "run", Text: "echo 'héllo' > a.txt && cat a.txt"}}},
			{Say: "Then wait for a slow one.", Do: []studio.Step{{Action: "type", Text: "sleep 1; echo re''ady; cat"}, {Action: "key", Text: "Return"}, {Action: "wait", Target: "ready"}}}}})
	}
	for _, app := range []string{"mousepad", "gnome-text-editor", "gedit"} {
		if _, err := exec.LookPath(app); err == nil {
			scenes = append(scenes, studio.Scene{ID: "editor", Kind: "desktop", Launch: app, Presenter: true, Beats: []studio.Beat{
				{Say: "Write a note.", Do: []studio.Step{{Action: "click", X: 640, Y: 360}, {Action: "type", Text: "Hello from the desktop"}}}}})
			break
		}
	}
	if len(scenes) == 0 {
		t.Skip("needs xterm or a text editor")
	}
	f := newFakes(t)
	p, _ := f.project(studio.Config{})
	if err := p.SaveStoryboard(studio.Storyboard{Title: "T", Scenes: scenes}); err != nil {
		t.Fatal(err)
	}
	if err := p.Render(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if scenes[len(scenes)-1].ID == "editor" { // the empty screen is pure black; the window must cover it
		raw, _ := exec.Command("ffmpeg", "-v", "error", "-sseof", "-0.3", "-i", filepath.Join(p.Dir, "out", "scenes", "editor.mp4"),
			"-frames:v", "1", "-vf", "crop=60:60:1840:300,scale=1:1", "-f", "rawvideo", "-pix_fmt", "gray", "-").Output()
		if len(raw) != 1 || raw[0] < 8 {
			t.Errorf("the desktop window does not fill the screen: %v", raw)
		}
	}
	if scenes[0].ID == "shell" {
		if b, _ := os.ReadFile(filepath.Join(p.Dir, ".cache", "home", "a.txt")); string(b) != "héllo\n" {
			t.Errorf("the shell wrote %q", b)
		}
	}
}

func TestPresenterProviders(t *testing.T) {
	t.Parallel()
	long := strings.TrimSpace(strings.Repeat("Some words to say here. ", 11)) // about 9 s with the fake voice
	for _, c := range []struct {
		provider string
		say      []string
	}{{"higgsfield", []string{long, long}}, {"elevenlabs", []string{"Hello there."}}} {
		t.Run(c.provider, func(t *testing.T) {
			t.Parallel()
			f := newFakes(t)
			p, _ := f.project(studio.Config{Presenter: studio.Presenter{Provider: c.provider}})
			sc := studio.Scene{ID: "host", Kind: "presenter"}
			for _, s := range c.say {
				sc.Beats = append(sc.Beats, studio.Beat{Say: s})
			}
			if err := p.SaveStoryboard(studio.Storyboard{Title: "T", Scenes: []studio.Scene{sc}}); err != nil {
				t.Fatal(err)
			}
			if err := p.Render(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
			if c.provider == "elevenlabs" && (f.count("aurora") != 1 || f.count("wan") != 0) {
				t.Errorf("calls: %v", f.calls)
			}
			if c.provider == "higgsfield" {
				if len(f.wan) != 2 || f.wan[0] > 15 || f.wan[1] > 15 {
					t.Errorf("Wan was asked for %v seconds, want two parts of at most 15", f.wan)
				}
			}
			total := seconds(t, filepath.Join(p.Dir, "out", "video.mp4"))
			if c.provider == "higgsfield" && total < 18 {
				t.Errorf("the video lasts %.1f s, shorter than its narration", total)
			}
		})
	}
}

func TestSpendingLimits(t *testing.T) {
	t.Parallel()
	f := newFakes(t)
	p, _ := f.project(studio.Config{BudgetUSD: 0.7})
	sb := studio.Storyboard{Title: "T", Scenes: []studio.Scene{{ID: "a", Kind: "clip", Prompt: "A desk", Beats: []studio.Beat{{Say: "Hi."}}}}}
	if err := p.SaveStoryboard(sb); err != nil {
		t.Fatal(err)
	}
	// The image costs 0.50; the clip would take the run to 1.00.
	err := p.Render(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "stopped before spending") || f.count("clip") != 0 {
		t.Errorf("over budget: err=%v, clips submitted=%d", err, f.count("clip"))
	}
}

func TestInterruptedRunPaysOnce(t *testing.T) {
	t.Parallel()
	f := newFakes(t)
	f.stall = true
	p, _ := f.project(studio.Config{})
	if err := p.SaveStoryboard(studio.Storyboard{Title: "T", Scenes: []studio.Scene{{ID: "a", Kind: "clip", Prompt: "A desk", Beats: []studio.Beat{{Say: "Hi."}}}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for f.count("poll-clip-4") < 3 { // the clip is paid for and being made
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	if err := p.Render(ctx, ""); err == nil {
		t.Fatal("the run was not interrupted")
	}
	f.mu.Lock()
	f.stall = false
	f.mu.Unlock()
	if err := p.Render(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if f.count("image") != 1 || f.count("clip") != 1 || f.count("tts") != 1 {
		t.Errorf("paid more than once: %v", f.calls)
	}
}

func TestWebPage(t *testing.T) {
	t.Parallel()
	f := newFakes(t)
	root := t.TempDir()
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w // Serve prints its address
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- web.Serve(ctx, "127.0.0.1:0", root, func(dir string) (*studio.Project, error) {
			p, err := studio.Open(dir)
			if err == nil {
				p.API = f.api()
			}
			return p, err
		})
	}()
	line, _ := bufio.NewReader(r).ReadString('\n')
	os.Stdout = stdout
	entry := strings.TrimSpace(strings.TrimPrefix(line, "Open "))
	base, _, _ := strings.Cut(entry, "/?")
	defer func() { cancel(); <-served }()

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	do := func(c *http.Client, method, path, body string, header ...string) (int, string) {
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
			if header[i] == "Host" {
				req.Host = header[i+1]
			}
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	want := func(what string, code int, got int, body string) {
		t.Helper()
		if got != code {
			t.Errorf("%s: got %d, want %d: %.200s", what, got, code, body)
		}
	}
	code, body := do(browser, "GET", "/api/projects", "")
	want("without the token", 403, code, body)
	if res, err := browser.Get(entry); err != nil || res.StatusCode != 200 {
		t.Fatal("the printed address does not work", err)
	}
	code, body = do(browser, "POST", "/api/projects", "{}", "Sec-Fetch-Site", "cross-site")
	want("from another site", 403, code, body)
	code, body = do(browser, "GET", "/api/projects", "", "Host", "evil.test")
	want("under another host name", 421, code, body)

	code, body = do(browser, "POST", "/api/projects", `{"name":"demo","config":{"brief":"b","voice_id":"v","url":"`+f.URL+`","reset":"touch /tmp/owned"}}`)
	want("create", 200, code, body)
	if b, _ := os.ReadFile(filepath.Join(root, "demo", "studio.json")); strings.Contains(string(b), "owned") {
		t.Error("the web page could set the reset command")
	}
	code, body = do(browser, "PUT", "/api/projects/demo/storyboard", `{"title":"T","scenes":[{"id":"a","kind":"web","url":"http://elsewhere.test/","beats":[{"say":"Hi."}]}]}`)
	want("a storyboard that breaks the rules", 422, code, body)
	code, body = do(browser, "PUT", "/api/projects/demo/storyboard", `{"title":"T","scenes":[{"id":"home","kind":"web","title":"Hello","url":"`+f.URL+`/","beats":[{"say":"This is the projects page."}]}]}`)
	want("a good storyboard", 200, code, body)
	code, body = do(browser, "POST", "/api/projects/demo/run", `{"mode":"render"}`)
	want("run", 202, code, body)
	code, body = do(browser, "POST", "/api/projects/demo/run", `{"mode":"render"}`)
	want("a second run at the same time", 409, code, body)
	code, body = do(browser, "GET", "/api/projects/demo/events", "")
	if want("events", 200, code, body); !strings.Contains(body, "the video is ready") || !strings.Contains(body, "event: end") {
		t.Errorf("events:\n%s", body)
	}
	code, body = do(browser, "GET", "/api/projects/demo/out/video.mp4", "")
	want("video", 200, code, "")
	if len(body) < 10000 {
		t.Errorf("the video has %d bytes", len(body))
	}
	code, body = do(browser, "GET", "/api/projects/demo/out/..%2fstudio.json", "")
	if code == 200 {
		t.Errorf("files outside out/ are served: %s", body)
	}
	if hold := os.Getenv("HOLD"); hold != "" { // leaves the page open, to look at it
		os.WriteFile(hold, []byte(entry), 0o600)
		for exists := true; exists; time.Sleep(200 * time.Millisecond) {
			_, err := os.Stat(hold)
			exists = err == nil
		}
	}
}

// TestLiveClaude uses your real Claude Code login, so it only runs when asked to.
func TestLiveClaude(t *testing.T) {
	if os.Getenv("LIVE_CLAUDE") == "" {
		t.Skip("set LIVE_CLAUDE=1 to let the real Claude Code write a video")
	}
	f := newFakes(t)
	p, _ := f.project(studio.Config{ClaudeBudgetUSD: 2})
	p.API.Claude, p.API.HiggsKey = "claude", ""
	p.Config.Brief = "Show a new user how to create a project named Spring launch in Acme. Web scenes only, about 20 seconds in total."
	if err := p.Make(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.created, ","), "Spring launch") {
		t.Errorf("the app received %q", f.created)
	}
	b, _ := os.ReadFile(filepath.Join(p.Dir, "storyboard.json"))
	t.Logf("%s", b)
}
