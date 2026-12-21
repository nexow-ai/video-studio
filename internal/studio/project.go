// Package studio turns a brief into a narrated tutorial video.
package studio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Config is studio.json: everything the user, not Claude, decides.
type Config struct {
	Brief           string    `json:"brief"`
	URL             string    `json:"url,omitempty"`
	Hosts           []string  `json:"hosts,omitempty"` // extra hosts web scenes may open
	Repo            string    `json:"repo,omitempty"`  // source code Claude may read
	VoiceID         string    `json:"voice_id"`
	BudgetUSD       float64   `json:"budget_usd"`        // Higgsfield cap per run
	ClaudeBudgetUSD float64   `json:"claude_budget_usd"` // cap per Claude call
	Presenter       Presenter `json:"presenter"`
	Reset           string    `json:"reset,omitempty"` // shell command run on the host before each pass
}

type Presenter struct {
	Provider   string  `json:"provider"`         // elevenlabs or higgsfield
	Image      string  `json:"image,omitempty"`  // portrait file, relative to the project
	Prompt     string  `json:"prompt,omitempty"` // used to generate a portrait when Image is empty
	MaxSeconds float64 `json:"max_seconds"`
}

type Event struct {
	Stage   string `json:"stage"`
	Scene   string `json:"scene,omitempty"`
	Message string `json:"message"`
	Error   bool   `json:"error,omitempty"`
}

type Project struct {
	Dir    string
	Config Config
	Emit   func(Event)
	API    API
	spent  float64 // Higgsfield USD submitted in this run
}

// API holds endpoints and keys; tests point it at local stand-ins.
type API struct {
	ElevenURL, ElevenKey string
	HiggsURL, HiggsKey   string        // key is "id:secret"
	Claude               string        // claude binary
	Poll                 time.Duration // first wait between status checks
}

func apiFromEnv() API {
	a := API{ElevenURL: "https://api.elevenlabs.io", ElevenKey: os.Getenv("ELEVENLABS_API_KEY"),
		HiggsURL: "https://api.higgsfield.ai", Claude: "claude", Poll: 2 * time.Second}
	if id, secret := os.Getenv("HF_API_KEY_ID"), os.Getenv("HF_API_KEY_SECRET"); id != "" && secret != "" {
		a.HiggsKey = id + ":" + secret
	}
	return a
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func ValidName(s string) bool { return nameRE.MatchString(s) }

func (c *Config) defaults() {
	if c.BudgetUSD == 0 {
		c.BudgetUSD = 10
	}
	if c.ClaudeBudgetUSD == 0 {
		c.ClaudeBudgetUSD = 5
	}
	if c.Presenter.Provider == "" {
		c.Presenter.Provider = "elevenlabs"
	}
	if c.Presenter.MaxSeconds == 0 {
		c.Presenter.MaxSeconds = 60
	}
	if c.Presenter.Prompt == "" {
		c.Presenter.Prompt = "Studio portrait of a friendly software instructor facing the camera, shoulders up, mouth closed, soft key light, plain grey background"
	}
}

func (c Config) validate() error {
	if strings.TrimSpace(c.Brief) == "" {
		return errors.New("studio.json: brief is empty")
	}
	if c.URL != "" {
		if u, err := url.Parse(c.URL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("studio.json: url %q must be an http(s) address", c.URL)
		}
	}
	if p := c.Presenter.Provider; p != "elevenlabs" && p != "higgsfield" {
		return fmt.Errorf("studio.json: presenter.provider %q must be elevenlabs or higgsfield", p)
	}
	return nil
}

// Create makes a new project folder. It refuses to touch an existing project.
func Create(dir string, c Config) (*Project, error) {
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "studio.json")); err == nil {
		return nil, fmt.Errorf("%s already holds a project", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := writeJSON(filepath.Join(dir, "studio.json"), c); err != nil {
		return nil, err
	}
	return Open(dir)
}

func Open(dir string) (*Project, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Project{Dir: dir, Emit: func(Event) {}, API: apiFromEnv()}
	if err := readJSON(filepath.Join(dir, "studio.json"), &p.Config); err != nil {
		return nil, err
	}
	p.Config.defaults()
	return p, p.Config.validate()
}

func (p *Project) SaveConfig(c Config) error {
	c.defaults()
	if err := c.validate(); err != nil {
		return err
	}
	p.Config = c
	return writeJSON(filepath.Join(p.Dir, "studio.json"), c)
}

func (p *Project) path(elem ...string) string {
	return filepath.Join(append([]string{p.Dir}, elem...)...)
}

func (p *Project) cache(elem ...string) string {
	return p.path(append([]string{".cache"}, elem...)...)
}

func (p *Project) say(stage, scene, format string, a ...any) {
	p.Emit(Event{Stage: stage, Scene: scene, Message: fmt.Sprintf(format, a...)})
}

// allowedHost reports whether web scenes may open u.
func (c Config) allowedHost(u string) bool {
	x, err := url.Parse(u)
	if err != nil || (x.Scheme != "http" && x.Scheme != "https") {
		return false
	}
	home, _ := url.Parse(c.URL)
	return (home != nil && home.Host != "" && x.Host == home.Host) || slices.Contains(c.Hosts, x.Host)
}

func hashOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs are hashed
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:10])
}

// cached returns .cache/<kind>/<hash of key><ext>, calling build only when it is
// missing. build writes to a temporary path, so an interrupted build leaves no entry.
func (p *Project) cached(kind, ext string, key any, build func(tmp string) error) (string, error) {
	dst := p.cache(kind, hashOf(key)+ext)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	tmp := p.cache(kind, "tmp-"+filepath.Base(dst))
	if err := os.RemoveAll(tmp); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := build(tmp); err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

// lock takes an exclusive lock on .cache/<name>, shared between processes.
func (p *Project) lock(name string, wait bool) (func(), error) {
	if err := os.MkdirAll(p.cache(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.cache(name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, fmt.Errorf("another run is using this project: %w", err)
	}
	return func() { f.Close() }, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// run executes a command and puts the end of its output in the error.
func run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s: %w\n%s", name, err, tail(string(out), 1500))
	}
	return string(out), nil
}

func ffmpeg(ctx context.Context, args ...string) error {
	_, err := run(ctx, "ffmpeg", append([]string{"-hide_banner", "-nostdin", "-v", "error", "-y"}, args...)...)
	return err
}

func duration(ctx context.Context, path string) (float64, error) {
	out, err := run(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path)
	if err != nil {
		return 0, err
	}
	var d float64
	if _, err := fmt.Sscan(out, &d); err != nil {
		return 0, fmt.Errorf("no duration in %s: %w", path, err)
	}
	return d, nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = "…" + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var httpc = &http.Client{Timeout: 5 * time.Minute}

type httpError struct {
	Status int
	Body   string
	Retry  time.Duration
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, tail(e.Body, 600)) }

// call sends JSON and decodes JSON. It never retries: callers know what is safe to repeat.
func call(ctx context.Context, method, u string, header map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		e := &httpError{Status: res.StatusCode, Body: string(b)}
		var s int
		if _, err := fmt.Sscan(res.Header.Get("Retry-After"), &s); err == nil {
			e.Retry = time.Duration(s) * time.Second
		}
		return e
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// retry repeats f on network errors, 429 and 5xx. Only use it for calls that are
// free, cost cents at most, or carry an idempotency key.
func retry(ctx context.Context, f func() error) error {
	wait := time.Second
	for try := 1; ; try++ {
		err := f()
		var he *httpError
		if err == nil || ctx.Err() != nil || try == 6 ||
			(errors.As(err, &he) && he.Status != 429 && he.Status < 500) {
			return err
		}
		d := wait
		if he != nil && he.Retry > 0 {
			d = min(he.Retry, 2*time.Minute)
		}
		if err := sleep(ctx, d); err != nil {
			return err
		}
		wait *= 2
	}
}

func download(ctx context.Context, u, path string) error {
	return retry(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return err
		}
		res, err := httpc.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return &httpError{Status: res.StatusCode, Body: "download failed"}
		}
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, res.Body); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
}
