package studio

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const voiceModel = "eleven_multilingual_v2"

// voice is the narration of one beat. Chars, Starts and Ends time every character.
type voice struct {
	Audio  string    `json:"-"`
	Text   string    `json:"text"`
	Dur    float64   `json:"dur"`
	Chars  []string  `json:"chars"`
	Starts []float64 `json:"starts"`
	Ends   []float64 `json:"ends"`
}

func (p *Project) eleven() map[string]string { return map[string]string{"xi-api-key": p.API.ElevenKey} }

// narrate voices every beat of a scene. Beats without text get an empty voice.
func (p *Project) narrate(ctx context.Context, sc Scene) ([]voice, error) {
	out := make([]voice, len(sc.Beats))
	for i, b := range sc.Beats {
		text := strings.TrimSpace(b.Say)
		if text == "" {
			continue
		}
		// Neighbouring text only shapes the intonation, so it is not part of the key.
		dir, err := p.cached("voice", "", []string{voiceModel, p.Config.VoiceID, text}, func(tmp string) error {
			p.say("voice", sc.ID, "narrating beat %d of %d", i+1, len(sc.Beats))
			body := map[string]any{"text": text, "model_id": voiceModel}
			if i > 0 && sc.Beats[i-1].Say != "" {
				body["previous_text"] = sc.Beats[i-1].Say
			}
			if i+1 < len(sc.Beats) && sc.Beats[i+1].Say != "" {
				body["next_text"] = sc.Beats[i+1].Say
			}
			var res struct {
				Audio     string `json:"audio_base64"`
				Alignment *struct {
					Chars  []string  `json:"characters"`
					Starts []float64 `json:"character_start_times_seconds"`
					Ends   []float64 `json:"character_end_times_seconds"`
				} `json:"alignment"`
			}
			err := retry(ctx, func() error {
				return call(ctx, "POST", p.API.ElevenURL+"/v1/text-to-speech/"+p.Config.VoiceID+"/with-timestamps?output_format=mp3_44100_128", p.eleven(), body, &res)
			})
			if err != nil {
				return fmt.Errorf("ElevenLabs voice: %w", err)
			}
			mp3, err := base64.StdEncoding.DecodeString(res.Audio)
			if err != nil || len(mp3) == 0 {
				return errors.New("ElevenLabs returned no audio")
			}
			if err := os.MkdirAll(tmp, 0o755); err != nil {
				return err
			}
			audio := filepath.Join(tmp, "voice.mp3")
			if err := os.WriteFile(audio, mp3, 0o644); err != nil {
				return err
			}
			v := voice{Text: text}
			if v.Dur, err = duration(ctx, audio); err != nil {
				return err
			}
			if a := res.Alignment; a != nil && len(a.Chars) == len(a.Starts) && len(a.Chars) == len(a.Ends) {
				v.Chars, v.Starts, v.Ends = a.Chars, a.Starts, a.Ends
			}
			return writeJSON(filepath.Join(tmp, "voice.json"), v)
		})
		if err != nil {
			return nil, err
		}
		if err := readJSON(filepath.Join(dir, "voice.json"), &out[i]); err != nil {
			return nil, err
		}
		out[i].Audio = filepath.Join(dir, "voice.mp3")
	}
	return out, nil
}

// aurora makes a lip-synced video from a portrait and speech of at most 59.7 s.
// The generation id is saved first, so an interrupted run collects the video it
// already paid for.
func (p *Project) aurora(ctx context.Context, key, scene, png, wav, out string) error {
	job := p.cache("jobs", key+".json")
	var saved struct {
		ID string `json:"id"`
	}
	if readJSON(job, &saved) != nil || saved.ID == "" {
		mp3 := wav + ".mp3" // inline uploads are limited to 25 MB
		if err := ffmpeg(ctx, "-i", wav, "-b:a", "192k", mp3); err != nil {
			return err
		}
		defer os.Remove(mp3)
		audio, err1 := inline(mp3, "audio/mpeg")
		image, err2 := inline(png, "image/png")
		if err := errors.Join(err1, err2); err != nil {
			return err
		}
		p.say("generate", scene, "ElevenLabs is making the presenter")
		// This request has no idempotency key, so only an explicit refusal is retried.
		for try := 0; ; try++ {
			err := call(ctx, "POST", p.API.ElevenURL+"/v1/flows/video", p.eleven(),
				map[string]any{"model_id": "creatify-aurora-2", "audio": audio, "image": image, "resolution": "1080p"}, &saved)
			var he *httpError
			if errors.As(err, &he) && he.Status == http.StatusTooManyRequests && try < 5 {
				if err := sleep(ctx, max(he.Retry, 10*p.API.Poll)); err != nil {
					return err
				}
				continue
			}
			if errors.As(err, &he) && he.Status == http.StatusPaymentRequired {
				return fmt.Errorf("the ElevenLabs presenter needs a Pro plan or above: %w", err)
			}
			if err != nil {
				return fmt.Errorf("ElevenLabs presenter: %w", err)
			}
			break
		}
		if err := errors.Join(os.MkdirAll(p.cache("jobs"), 0o755), writeJSON(job, saved)); err != nil {
			return err
		}
	}
	for end := time.Now().Add(30 * time.Minute); time.Now().Before(end); {
		var st struct {
			Status  string `json:"status"`
			Reason  string `json:"failure_reason"`
			Message string `json:"error_message"`
			URL     string `json:"content_url"`
		}
		if err := retry(ctx, func() error {
			return call(ctx, "GET", p.API.ElevenURL+"/v1/flows/video/"+saved.ID, p.eleven(), nil, &st)
		}); err != nil {
			return fmt.Errorf("ElevenLabs presenter: %w", err)
		}
		switch st.Status {
		case "completed":
			return download(ctx, st.URL, out)
		case "failed":
			os.Remove(job)
			return fmt.Errorf("ElevenLabs presenter failed: %s: %s", st.Reason, st.Message)
		}
		if err := sleep(ctx, 5*p.API.Poll); err != nil { // they ask for 10 s between checks
			return err
		}
	}
	return errors.New("ElevenLabs presenter took over 30 minutes; run again to keep waiting for it")
}

func inline(path, mime string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) > 25<<20 {
		return nil, fmt.Errorf("%s is over the 25 MB upload limit", filepath.Base(path))
	}
	return map[string]string{"type": "inline_base64", "mime_type": mime, "content_base64": base64.StdEncoding.EncodeToString(b)}, nil
}
