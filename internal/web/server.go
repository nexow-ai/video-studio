// Package web is the local page for creating, editing and rendering projects.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nexow-ai/video-studio/internal/studio"
)

//go:embed index.html
var indexHTML []byte

type server struct {
	ctx   context.Context
	root  string // folder that holds the projects
	host  string // address we answer to
	token string
	open  func(dir string) (*studio.Project, error)
	mu    sync.Mutex
	runs  map[string]*job
}

// job is the latest run of a project.
type job struct {
	mu      sync.Mutex
	events  []studio.Event
	done    bool
	changed chan struct{} // closed and replaced whenever something is added
	cancel  context.CancelFunc
}

func (j *job) add(e studio.Event, done bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events, j.done = append(j.events, e), done
	close(j.changed)
	j.changed = make(chan struct{})
}

func (j *job) after(n int) ([]studio.Event, bool, chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.events[n:len(j.events):len(j.events)], j.done, j.changed
}

// Serve runs until ctx ends. It only listens on this computer.
func Serve(ctx context.Context, addr, root string, open func(dir string) (*studio.Project, error)) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s is not a loopback address; this page can spend money, so it stays on this computer", host)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s := &server{ctx: ctx, root: root, host: l.Addr().String(), token: rand.Text(), open: open, runs: map[string]*job{}}
	fmt.Printf("Open http://%s/?token=%s\n", s.host, s.token)
	h := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); h.Close() }()
	if err := h.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return s.wait()
}

// wait lets cancelled runs shut down their displays.
func (s *server) wait() error {
	for _, j := range s.runs {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if _, done, _ := j.after(0); done {
				break
			}
		}
	}
	return nil
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/projects", s.list)
	mux.HandleFunc("POST /api/projects", s.create)
	mux.HandleFunc("GET /api/projects/{name}", s.with(s.get))
	mux.HandleFunc("PUT /api/projects/{name}/config", s.with(s.putConfig))
	mux.HandleFunc("PUT /api/projects/{name}/storyboard", s.with(s.putStoryboard))
	mux.HandleFunc("POST /api/projects/{name}/run", s.with(s.run))
	mux.HandleFunc("POST /api/projects/{name}/stop", s.with(s.stop))
	mux.HandleFunc("GET /api/projects/{name}/events", s.with(s.events))
	mux.HandleFunc("GET /api/projects/{name}/out/{file...}", s.with(s.out))
	return s.guard(http.NewCrossOriginProtection().Handler(mux))
}

// guard lets in only a browser that was given the token. Checking Host stops other
// sites from reaching this page through DNS tricks.
func (s *server) guard(next http.Handler) http.Handler {
	good := func(t string) bool { return subtle.ConstantTimeCompare([]byte(t), []byte(s.token)) == 1 }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.host {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if t := r.URL.Query().Get("token"); r.Method == "GET" && r.URL.Path == "/" && good(t) {
			http.SetCookie(w, &http.Cookie{Name: "video-studio", Value: t, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie("video-studio"); err != nil || !good(c.Value) {
			http.Error(w, "Open the address that video-studio serve printed.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func fail(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func (s *server) with(f func(http.ResponseWriter, *http.Request, *studio.Project)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !studio.ValidName(name) {
			fail(w, http.StatusNotFound, errors.New("no such project"))
			return
		}
		p, err := s.open(filepath.Join(s.root, name))
		if errors.Is(err, os.ErrNotExist) {
			fail(w, http.StatusNotFound, errors.New("no such project"))
			return
		}
		if err != nil {
			fail(w, http.StatusUnprocessableEntity, err)
			return
		}
		f(w, r, p)
	}
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	files, _ := filepath.Glob(filepath.Join(s.root, "*", "studio.json"))
	names := []string{}
	for _, f := range files {
		if n := filepath.Base(filepath.Dir(f)); studio.ValidName(n) {
			names = append(names, n)
		}
	}
	reply(w, names)
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name   string        `json:"name"`
		Config studio.Config `json:"config"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !studio.ValidName(in.Name) {
		fail(w, http.StatusUnprocessableEntity, errors.New("the name can use lowercase letters, digits and dashes"))
		return
	}
	in.Config.Reset = "" // see putConfig
	if _, err := studio.Create(filepath.Join(s.root, in.Name), in.Config); err != nil {
		fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	reply(w, map[string]string{"name": in.Name})
}

func (s *server) current(name string) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[name]
}

func (s *server) get(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	out := map[string]any{"config": p.Config, "running": false}
	sb, err := p.Storyboard()
	if !errors.Is(err, os.ErrNotExist) {
		out["storyboard"] = sb
		if err != nil {
			out["problem"] = err.Error()
		}
	}
	if j := s.current(r.PathValue("name")); j != nil {
		_, done, _ := j.after(0)
		out["running"] = !done
	}
	files := map[string]int64{} // output file to change time, so the page reloads new videos
	for _, pat := range []string{"*.mp4", "*.srt", "scenes/*.mp4"} {
		found, _ := filepath.Glob(filepath.Join(p.Dir, "out", pat))
		for _, f := range found {
			if fi, err := os.Stat(f); err == nil {
				rel, _ := filepath.Rel(filepath.Join(p.Dir, "out"), f)
				files[filepath.ToSlash(rel)] = fi.ModTime().UnixMilli()
			}
		}
	}
	out["files"] = files
	reply(w, out)
}

func (s *server) putConfig(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	var c studio.Config
	if !decode(w, r, &c) {
		return
	}
	c.Reset = p.Config.Reset // runs on the host, so it can only be set by editing studio.json
	if err := p.SaveConfig(c); err != nil {
		fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	reply(w, p.Config)
}

func (s *server) putStoryboard(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	var sb studio.Storyboard
	if !decode(w, r, &sb) {
		return
	}
	if j := s.current(r.PathValue("name")); j != nil {
		if _, done, _ := j.after(0); !done {
			fail(w, http.StatusConflict, errors.New("a run is using the storyboard; stop it or wait"))
			return
		}
	}
	if err := p.SaveStoryboard(sb); err != nil {
		fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	reply(w, sb)
}

func (s *server) run(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	var in struct {
		Mode string `json:"mode"` // make or render
		Redo string `json:"redo"` // scene to record again
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Mode != "make" && in.Mode != "render" {
		fail(w, http.StatusBadRequest, errors.New("mode must be make or render"))
		return
	}
	name := r.PathValue("name")
	ctx, cancel := context.WithCancel(s.ctx)
	j := &job{changed: make(chan struct{}), cancel: cancel}
	s.mu.Lock()
	if old := s.runs[name]; old != nil {
		if _, done, _ := old.after(0); !done {
			s.mu.Unlock()
			cancel()
			fail(w, http.StatusConflict, errors.New("this project is already running"))
			return
		}
	}
	s.runs[name] = j
	s.mu.Unlock()
	p.Emit = func(e studio.Event) { j.add(e, false) }
	go func() {
		defer cancel()
		var err error
		if in.Mode == "make" {
			err = p.Make(ctx)
		} else {
			err = p.Render(ctx, in.Redo)
		}
		switch {
		case ctx.Err() != nil:
			j.add(studio.Event{Stage: "stopped", Message: "the run was stopped"}, true)
		case err != nil:
			j.add(studio.Event{Stage: "failed", Message: err.Error(), Error: true}, true)
		default:
			j.add(studio.Event{Stage: "finished", Message: "the video is ready"}, true)
		}
	}()
	w.WriteHeader(http.StatusAccepted)
}

func (s *server) stop(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	if j := s.current(r.PathValue("name")); j != nil {
		j.cancel()
	}
	w.WriteHeader(http.StatusAccepted)
}

// events streams the latest run from its beginning and ends when the run does.
func (s *server) events(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	flush := http.NewResponseController(w).Flush
	j := s.current(r.PathValue("name"))
	for n := 0; j != nil; {
		events, done, changed := j.after(n)
		for _, e := range events {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		n += len(events)
		if flush() != nil || done {
			break
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		}
	}
	fmt.Fprint(w, "event: end\ndata: {}\n\n")
	flush()
}

func (s *server) out(w http.ResponseWriter, r *http.Request, p *studio.Project) {
	root, err := os.OpenRoot(filepath.Join(p.Dir, "out")) // cannot be escaped with .. or links
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFileFS(w, r, root.FS(), r.PathValue("file"))
}
