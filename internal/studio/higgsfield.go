package studio

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	imageModel     = "higgsfield-ai/soul/v2/standard"
	clipModel      = "kling-video/v4.5-preview/image-to-video"
	presenterModel = "wan/v2.7/image-to-video"
)

func (p *Project) higgs() map[string]string {
	return map[string]string{"Authorization": "Key " + p.API.HiggsKey}
}

type higgsJob struct {
	Key       string         `json:"key"` // idempotency key
	Body      map[string]any `json:"body"`
	StatusURL string         `json:"status_url"`
}

// generate runs one Higgsfield job and returns the address of its output. The job
// is saved before it is submitted and again before it is polled, so an interrupted
// run resumes the same job instead of paying for another.
func (p *Project) generate(ctx context.Context, key, scene, model string, body func() (map[string]any, error)) (string, error) {
	file := p.cache("jobs", key+".json")
	var job higgsJob
	if readJSON(file, &job) != nil || job.Key == "" {
		b, err := body()
		if err != nil {
			return "", err
		}
		job = higgsJob{Key: rand.Text(), Body: b}
	}
	if job.StatusURL == "" {
		var est struct {
			USD string `json:"usd"`
		}
		if err := retry(ctx, func() error {
			return call(ctx, "POST", p.API.HiggsURL+"/estimate/"+model, p.higgs(), job.Body, &est)
		}); err != nil {
			return "", fmt.Errorf("Higgsfield price check: %w", err)
		}
		usd, err := strconv.ParseFloat(est.USD, 64)
		if err != nil {
			return "", fmt.Errorf("Higgsfield price check returned %q", est.USD)
		}
		if p.spent+usd > p.Config.BudgetUSD {
			return "", fmt.Errorf("stopped before spending: this job costs $%.2f and $%.2f of the $%.2f budget_usd is used", usd, p.spent, p.Config.BudgetUSD)
		}
		if err := errors.Join(os.MkdirAll(p.cache("jobs"), 0o755), writeJSON(file, job)); err != nil {
			return "", err
		}
		h := p.higgs()
		h["Idempotency-Key"] = job.Key
		var res struct {
			StatusURL string `json:"status_url"`
		}
		if err := retry(ctx, func() error {
			return call(ctx, "POST", p.API.HiggsURL+"/"+model, h, job.Body, &res)
		}); err != nil {
			return "", fmt.Errorf("Higgsfield %s: %w", model, err)
		}
		p.spent += usd
		p.say("generate", scene, "Higgsfield job started, $%.2f ($%.2f this run)", usd, p.spent)
		// The key is sent to this address, so it must be Higgsfield's.
		if !strings.HasPrefix(res.StatusURL, p.API.HiggsURL+"/") {
			return "", fmt.Errorf("Higgsfield returned an unexpected status address %q", res.StatusURL)
		}
		job.StatusURL = res.StatusURL
		if err := writeJSON(file, job); err != nil {
			return "", err
		}
	}
	wait := p.API.Poll
	for end := time.Now().Add(30 * time.Minute); time.Now().Before(end); {
		var st struct {
			Status string `json:"status"`
			Error  any    `json:"error"`
			Video  struct {
				URL string `json:"url"`
			} `json:"video"`
			Images []struct {
				URL string `json:"url"`
			} `json:"images"`
		}
		err := retry(ctx, func() error { return call(ctx, "GET", job.StatusURL, p.higgs(), nil, &st) })
		var he *httpError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			os.Remove(file)
			return "", errors.New("Higgsfield no longer has this job (results are kept 7 days); run again to redo it")
		}
		if err != nil {
			return "", fmt.Errorf("Higgsfield status: %w", err)
		}
		switch st.Status {
		case "completed":
			if st.Video.URL != "" {
				return st.Video.URL, nil
			}
			if len(st.Images) > 0 && st.Images[0].URL != "" {
				return st.Images[0].URL, nil
			}
			return "", errors.New("Higgsfield finished without an output")
		case "failed", "nsfw", "canceled":
			os.Remove(file)
			return "", fmt.Errorf("Higgsfield job ended as %s (not charged): %v", st.Status, st.Error)
		}
		if err := sleep(ctx, wait); err != nil {
			return "", err
		}
		wait = min(wait*3/2, 5*p.API.Poll)
	}
	return "", errors.New("Higgsfield took over 30 minutes; run again to keep waiting for it")
}

// upload stores a local file with Higgsfield and returns its public address.
func (p *Project) upload(ctx context.Context, path, mime string) (string, error) {
	var res struct {
		Public  string            `json:"public_url"`
		Upload  string            `json:"upload_url"`
		Headers map[string]string `json:"upload_headers"`
	}
	if err := retry(ctx, func() error {
		return call(ctx, "POST", p.API.HiggsURL+"/files/generate-upload-url", p.higgs(), map[string]string{"content_type": mime}, &res)
	}); err != nil {
		return "", fmt.Errorf("Higgsfield upload: %w", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return res.Public, retry(ctx, func() error {
		// Storage gets only its own headers, never our credentials.
		req, err := http.NewRequestWithContext(ctx, "PUT", res.Upload, bytes.NewReader(b))
		if err != nil {
			return err
		}
		for k, v := range res.Headers {
			req.Header.Set(k, v)
		}
		r, err := httpc.Do(req)
		if err != nil {
			return err
		}
		r.Body.Close()
		if r.StatusCode/100 != 2 {
			return &httpError{Status: r.StatusCode, Body: "upload of " + filepath.Base(path) + " refused"}
		}
		return nil
	})
}

func (p *Project) image(ctx context.Context, scene, prompt string) (string, error) {
	return p.generate(ctx, hashOf([]string{imageModel, prompt}), scene, imageModel, func() (map[string]any, error) {
		return map[string]any{"prompt": prompt, "aspect_ratio": "16:9", "resolution": "1080p"}, nil
	})
}

// clip makes b-roll of at least secs seconds from a prompt.
func (p *Project) clip(ctx context.Context, sc Scene, secs float64) (string, error) {
	n := min(max(int(math.Ceil(secs)), 3), 45)
	key := []any{clipModel, sc.Prompt, n}
	return p.cached("clips", ".mp4", key, func(tmp string) error {
		u, err := p.generate(ctx, hashOf(key), sc.ID, clipModel, func() (map[string]any, error) {
			img, err := p.image(ctx, sc.ID, sc.Prompt)
			return map[string]any{"image_url": img, "prompt": sc.Prompt, "duration": n, "resolution": "1080p"}, err
		})
		if err != nil {
			return err
		}
		return download(ctx, u, tmp)
	})
}

// portrait returns the presenter as a PNG, generating it once if none was given.
func (p *Project) portrait(ctx context.Context) (string, error) {
	pr := p.Config.Presenter
	if pr.Image != "" {
		src := pr.Image
		if !filepath.IsAbs(src) {
			src = p.path(src)
		}
		b, err := os.ReadFile(src)
		if err != nil {
			return "", fmt.Errorf("presenter.image: %w", err)
		}
		return p.cached("portrait", ".png", []any{"file", b}, func(tmp string) error { return ffmpeg(ctx, "-i", src, "-frames:v", "1", tmp) })
	}
	if p.API.HiggsKey == "" {
		return "", errors.New("set presenter.image in studio.json, or the Higgsfield keys to generate a portrait")
	}
	return p.cached("portrait", ".png", []any{"prompt", pr.Prompt}, func(tmp string) error {
		u, err := p.image(ctx, "", pr.Prompt)
		if err != nil {
			return err
		}
		raw := tmp + ".download"
		defer os.Remove(raw)
		if err := download(ctx, u, raw); err != nil {
			return err
		}
		return ffmpeg(ctx, "-i", raw, "-frames:v", "1", tmp)
	})
}

// wan makes a presenter video of at most 15 s. Higgsfield documents its audio_url
// as "driving audio" and does not promise lip-sync.
func (p *Project) wan(ctx context.Context, key, scene, png, wav, out string, secs float64) error {
	u, err := p.generate(ctx, key, scene, presenterModel, func() (map[string]any, error) {
		img, err := p.upload(ctx, png, "image/png")
		if err != nil {
			return nil, err
		}
		snd, err := p.upload(ctx, wav, "audio/wav")
		return map[string]any{"image_url": img, "audio_url": snd, "resolution": "1080p",
			"duration": min(max(int(math.Ceil(secs)), 2), 15),
			"prompt":   "The person talks to the camera, lips in sync with the audio, natural small gestures, static camera"}, err
	})
	if err != nil {
		return err
	}
	return download(ctx, u, out)
}

// presenter turns the narration of a scene into a talking video of the same length.
// breaks are the preferred places to split long audio; words are the fallback.
func (p *Project) presenter(ctx context.Context, scene, wav string, key any, dur float64, breaks, words []float64) (string, error) {
	png, err := p.portrait(ctx)
	if err != nil {
		return "", err
	}
	provider, limit := p.Config.Presenter.Provider, 59.5
	if provider == "higgsfield" {
		limit = 15
	}
	full := []any{provider, filepath.Base(png), key}
	return p.cached("presenter", ".mp4", full, func(tmp string) error {
		work, err := os.MkdirTemp("", "video-studio-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		cuts := splitAt(dur, limit, breaks, words)
		var parts []string
		for i := 1; i < len(cuts); i++ {
			from, length := cuts[i-1], cuts[i]-cuts[i-1]
			piece, raw, part := filepath.Join(work, "in.wav"), filepath.Join(work, "raw.mp4"), filepath.Join(work, itoa(i)+".mp4")
			if err := ffmpeg(ctx, "-ss", secs(from), "-t", secs(length), "-i", wav, piece); err != nil {
				return err
			}
			job := hashOf([]any{full, i, from, length})
			if provider == "higgsfield" {
				err = p.wan(ctx, job, scene, png, piece, raw, length)
			} else {
				err = p.aurora(ctx, job, scene, png, piece, raw)
			}
			if err != nil {
				return err
			}
			if err := ffmpeg(ctx, append(append([]string{"-i", raw, "-an", "-vf", coverFilter}, draftArgs...), "-t", secs(length), part)...); err != nil {
				return err
			}
			parts = append(parts, part)
		}
		return concat(ctx, parts, tmp, "-c", "copy")
	})
}

// splitAt cuts 0..dur into pieces of at most limit seconds.
func splitAt(dur, limit float64, breaks, words []float64) []float64 {
	cuts := []float64{0}
	for from := 0.0; dur-from > limit; {
		next := 0.0
		for _, set := range [][]float64{breaks, words} {
			for _, t := range set {
				if t > from+limit/4 && t <= from+limit && t > next {
					next = t
				}
			}
			if next > 0 {
				break
			}
		}
		if next == 0 {
			next = from + limit
		}
		cuts = append(cuts, next)
		from = next
	}
	return append(cuts, dur)
}
