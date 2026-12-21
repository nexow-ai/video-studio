package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Storyboard loads and checks storyboard.json.
func (p *Project) Storyboard() (Storyboard, error) {
	var sb Storyboard
	if err := readJSON(p.path("storyboard.json"), &sb); err != nil {
		return sb, err
	}
	return sb, p.check(sb)
}

func (p *Project) SaveStoryboard(sb Storyboard) error {
	if err := p.check(sb); err != nil {
		return err
	}
	return writeJSON(p.path("storyboard.json"), sb)
}

func (p *Project) check(sb Storyboard) error {
	err := sb.validate(p.Config)
	for _, s := range sb.Scenes {
		if s.Kind == "clip" && p.API.HiggsKey == "" {
			err = errors.Join(err, fmt.Errorf("scene %s: clips need HF_API_KEY_ID and HF_API_KEY_SECRET", s.ID))
		}
		if s.Kind == "presenter" || s.Presenter {
			if e := p.presenterReady(); e != nil {
				err = errors.Join(err, fmt.Errorf("scene %s: %w", s.ID, e))
			}
		}
	}
	return err
}

func (p *Project) presenterReady() error {
	if p.Config.Presenter.Provider == "higgsfield" && p.API.HiggsKey == "" {
		return errors.New("the higgsfield presenter needs HF_API_KEY_ID and HF_API_KEY_SECRET")
	}
	if p.Config.Presenter.Image == "" && p.API.HiggsKey == "" {
		return errors.New("the presenter needs presenter.image in studio.json, or Higgsfield keys to generate one")
	}
	return nil
}

// Probe performs one scene quickly and describes what is on screen. Claude uses it
// to explore the app.
func (p *Project) Probe(ctx context.Context, scene []byte) (any, error) {
	var sc Scene
	if err := json.Unmarshal(scene, &sc); err != nil {
		return nil, fmt.Errorf("the scene is not valid JSON: %w", err)
	}
	if sc.ID == "" {
		sc.ID = "probe"
	}
	if len(sc.Beats) == 0 {
		sc.Beats = []Beat{{}}
	}
	if !sc.recorded() {
		return nil, errors.New("only web, terminal and desktop scenes can be probed")
	}
	if err := (Storyboard{Scenes: []Scene{sc}}).validate(p.Config); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := p.onStage(ctx, sc, true, func(a *actor) error {
		for i, b := range sc.Beats {
			if err := a.beat(b); err != nil {
				out["error"] = fmt.Sprintf("beat %d, %v", i+1, err)
				break
			}
		}
		shot := p.cache("shots", "probe-"+hashOf(sc)+".png")
		if err := a.shot(shot); err != nil {
			return err
		}
		out["screenshot"] = shot
		if sc.Kind == "terminal" {
			out["screen"] = a.screenText()
		}
		if sc.Kind == "web" {
			page, err := a.outline()
			if err != nil {
				return err
			}
			out["page"] = page
		}
		return nil
	})
	return out, err
}

// onStage opens a scene on a fresh display. Only one runs at a time per project,
// because scenes share a browser profile and a home folder.
func (p *Project) onStage(ctx context.Context, sc Scene, fast bool, f func(*actor) error) error {
	unlock, err := p.lock("stage.lock", true)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := newStage(ctx, fast)
	if err != nil {
		return err
	}
	defer s.close()
	a, err := p.open(s, sc)
	if err != nil {
		return err
	}
	defer a.done()
	return f(a)
}

type sceneReport struct {
	Scene       string   `json:"scene"`
	Error       string   `json:"error,omitempty"`
	Screenshots []string `json:"screenshots,omitempty"` // one per beat that was performed
}

func (p *Project) rehearse(ctx context.Context, sc Scene) sceneReport {
	r := sceneReport{Scene: sc.ID}
	err := p.onStage(ctx, sc, true, func(a *actor) error {
		for i, b := range sc.Beats {
			err := a.beat(b)
			shot := p.cache("shots", fmt.Sprintf("%s-%d.png", sc.ID, i+1))
			if e := a.shot(shot); e == nil {
				r.Screenshots = append(r.Screenshots, shot)
			}
			if err != nil {
				return fmt.Errorf("beat %d, %w", i+1, err)
			}
		}
		return nil
	})
	if err != nil {
		r.Error = err.Error()
	}
	return r
}

// reset returns the app and the scratch home folder to their starting state.
func (p *Project) reset(ctx context.Context) error {
	if err := os.RemoveAll(p.cache("home")); err != nil {
		return err
	}
	if p.Config.Reset == "" {
		return nil
	}
	p.say("reset", "", "running the reset command")
	c := exec.CommandContext(ctx, "sh", "-c", p.Config.Reset)
	c.Dir, c.Env = p.Dir, cleanEnv()
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("the reset command failed: %w\n%s", err, tail(string(out), 1500))
	}
	return nil
}

// Make runs everything: Claude writes the storyboard, repairs it until every scene
// performs cleanly, and then the video is rendered.
func (p *Project) Make(ctx context.Context) error {
	unlock, err := p.lock("run.lock", false)
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.preflight(); err != nil {
		return err
	}
	c := &claude{p: p}
	p.say("author", "", "Claude is exploring the app and writing the storyboard")
	sb, err := c.author(ctx)
	if err != nil {
		return err
	}
	const rounds = 3
	for round := 1; ; round++ {
		if err := p.SaveStoryboard(sb); err != nil {
			return err
		}
		if err := p.reset(ctx); err != nil {
			return err
		}
		reports, failed := []sceneReport{}, 0
		for _, sc := range sb.Scenes {
			if !sc.recorded() {
				continue
			}
			p.say("dry run", sc.ID, "round %d", round)
			r := p.rehearse(ctx, sc)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.Error != "" {
				failed++
				p.Emit(Event{Stage: "dry run", Scene: sc.ID, Message: r.Error, Error: true})
			}
			reports = append(reports, r)
		}
		if round > rounds {
			if failed > 0 {
				return fmt.Errorf("%d scenes still fail after %d repairs; fix storyboard.json and run render", failed, rounds)
			}
			break
		}
		p.say("review", "", "Claude is checking the screenshots")
		ok, next, err := c.review(ctx, reports)
		if err != nil {
			return err
		}
		if ok && failed == 0 {
			break
		}
		if !ok {
			sb = next
		}
	}
	return p.render(ctx, true)
}

// Render makes the video from the current storyboard. Only changed scenes are redone.
// redo names a scene to record again even if nothing changed.
func (p *Project) Render(ctx context.Context, redo string) error {
	unlock, err := p.lock("run.lock", false)
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.preflight(); err != nil {
		return err
	}
	if redo != "" {
		sb, err := p.Storyboard()
		if err != nil {
			return err
		}
		found := false
		for _, sc := range sb.Scenes {
			if sc.ID == redo && sc.recorded() {
				vs, err := p.narrate(ctx, sc)
				if err != nil {
					return err
				}
				found = true
				if err := os.RemoveAll(p.cache("takes", hashOf(takeKey(sc, vs)))); err != nil {
					return err
				}
			}
		}
		if !found {
			return fmt.Errorf("there is no recorded scene %q", redo)
		}
	}
	return p.render(ctx, false)
}

func (p *Project) preflight() error {
	var errs []error
	if p.API.ElevenKey == "" {
		errs = append(errs, errors.New("ELEVENLABS_API_KEY is not set"))
	}
	if p.Config.VoiceID == "" {
		errs = append(errs, errors.New("voice_id is empty in studio.json; copy a voice ID from ElevenLabs"))
	}
	return errors.Join(errs...)
}

func takeKey(sc Scene, vs []voice) any {
	sc.Title, sc.Presenter = "", false // drawn later, so they do not need a new recording
	sc.Beats = slices.Clone(sc.Beats)
	durs := []float64{}
	for i := range sc.Beats {
		sc.Beats[i].Say = strings.TrimSpace(sc.Beats[i].Say)
		durs = append(durs, vs[i].Dur)
	}
	return []any{sc, durs}
}

// record performs a scene in real time, giving each beat at least the time its
// narration needs.
func (p *Project) record(ctx context.Context, sc Scene, vs []voice) (take, error) {
	var t take
	dir, err := p.cached("takes", "", takeKey(sc, vs), func(tmp string) error {
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			return err
		}
		return p.onStage(ctx, sc, false, func(a *actor) error {
			t0, err := a.startCapture(filepath.Join(tmp, "video.mkv"))
			if err != nil {
				return err
			}
			defer a.stopCapture()
			now := func() float64 { return time.Since(t0).Seconds() }
			until := func(s float64) error { return sleep(ctx, time.Duration((s-now())*float64(time.Second))) }
			rec := take{}
			a.onClick = func(x, y int) { rec.Clicks = append(rec.Clicks, click{now(), now(), float64(x), float64(y)}) }
			if err := until(0.5); err != nil {
				return err
			}
			for i, b := range sc.Beats {
				start := now()
				rec.Starts = append(rec.Starts, start)
				if len(b.Do) > 0 { // let the narration announce the action
					if err := until(start + min(vs[i].Dur*0.3, 1.5)); err != nil {
						return err
					}
				}
				for j, st := range b.Do {
					if err := a.do(st); err != nil {
						return fmt.Errorf("beat %d, action %d (%s): %w", i+1, j+1, st.Action, err)
					}
					if n := len(rec.Clicks); n > 0 && now()-rec.Clicks[n-1].End < 3 {
						rec.Clicks[n-1].End = now() // typing after a click keeps the camera there
					}
				}
				if err := until(start + vs[i].Dur + 0.35); err != nil {
					return err
				}
			}
			if err := until(now() + 0.4); err != nil {
				return err
			}
			rec.Dur = now()
			if err := a.stopCapture(); err != nil {
				return err
			}
			return writeJSON(filepath.Join(tmp, "take.json"), rec)
		})
	})
	if err != nil {
		return t, err
	}
	t.Video = filepath.Join(dir, "video.mkv")
	return t, readJSON(filepath.Join(dir, "take.json"), &t)
}

// render voices, records, generates and joins. afterDryRun means the app holds the
// leftovers of a rehearsal, so it is reset and earlier scenes are replayed.
func (p *Project) render(ctx context.Context, afterDryRun bool) error {
	sb, err := p.Storyboard()
	if err != nil {
		return err
	}
	voices := make([][]voice, len(sb.Scenes))
	missing, any := -1, false // index of the last recording still to make
	for i, sc := range sb.Scenes {
		if voices[i], err = p.narrate(ctx, sc); err != nil {
			return fmt.Errorf("scene %s: %w", sc.ID, err)
		}
		if sc.recorded() {
			if _, err := os.Stat(p.cache("takes", hashOf(takeKey(sc, voices[i])))); err != nil {
				missing = i
			} else {
				any = true
			}
		}
	}
	if missing >= 0 && (afterDryRun || !any) {
		if err := p.reset(ctx); err != nil {
			return err
		}
	}

	takes := make([]take, len(sb.Scenes))
	presenterSecs := 0.0
	for i, sc := range sb.Scenes {
		if sc.recorded() {
			_, statErr := os.Stat(p.cache("takes", hashOf(takeKey(sc, voices[i]))))
			if statErr == nil && afterDryRun && i < missing {
				p.say("record", sc.ID, "unchanged; replaying it to bring the app up to date")
				if r := p.rehearse(ctx, sc); r.Error != "" {
					return fmt.Errorf("scene %s: %s", sc.ID, r.Error)
				}
			} else if statErr != nil {
				p.say("record", sc.ID, "recording")
			}
			if takes[i], err = p.record(ctx, sc, voices[i]); err != nil {
				return fmt.Errorf("scene %s: %w", sc.ID, err)
			}
		} else {
			takes[i] = narratedTake(voices[i])
		}
		if sc.Kind == "presenter" || sc.Presenter {
			presenterSecs += takes[i].Dur
		}
	}
	if m := p.Config.Presenter.MaxSeconds; presenterSecs > m {
		return fmt.Errorf("stopped before spending: the presenter is on screen for %.0f s, over presenter.max_seconds (%.0f)", presenterSecs, m)
	}

	parts, captions, offset := []string{}, []cue{}, 0.0
	if err := os.RemoveAll(p.path("out", "scenes")); err != nil {
		return err
	}
	if err := os.MkdirAll(p.path("out", "scenes"), 0o755); err != nil {
		return err
	}
	for i, sc := range sb.Scenes {
		part, err := p.finish(ctx, sc, takes[i], voices[i])
		if err != nil {
			return fmt.Errorf("scene %s: %w", sc.ID, err)
		}
		if err := os.Link(part, p.path("out", "scenes", sc.ID+".mp4")); err != nil {
			return err
		}
		parts = append(parts, part)
		for j, v := range voices[i] {
			captions = append(captions, cues(v, offset+takes[i].Starts[j])...)
		}
		d, err := duration(ctx, part)
		if err != nil {
			return err
		}
		offset += d
	}
	p.say("join", "", "joining %d scenes", len(parts))
	if err := join(ctx, parts, p.path("out", "video.mp4")); err != nil {
		return err
	}
	if err := os.WriteFile(p.path("out", "video.srt"), []byte(srt(captions)), 0o644); err != nil {
		return err
	}
	p.say("done", "", "%s (%.0f s, $%.2f on Higgsfield)", p.path("out", "video.mp4"), offset, p.spent)
	return nil
}

// finish generates what a scene still needs and renders it.
func (p *Project) finish(ctx context.Context, sc Scene, t take, vs []voice) (string, error) {
	var err error
	if sc.Kind == "clip" {
		if t.Video, err = p.clip(ctx, sc, t.Dur); err != nil {
			return "", err
		}
	}
	audioKey := []any{t.Starts, t.Dur}
	for _, v := range vs {
		audioKey = append(audioKey, filepath.Base(filepath.Dir(v.Audio)))
	}
	wav, err := p.cached("mix", ".wav", audioKey, func(tmp string) error { return mix(ctx, t, vs, tmp) })
	if err != nil {
		return "", err
	}
	face := ""
	if sc.Kind == "presenter" || sc.Presenter {
		if face, err = p.presenter(ctx, sc.ID, wav, audioKey, t.Dur, t.Starts, wordStarts(t, vs)); err != nil {
			return "", err
		}
	}
	if sc.Kind == "presenter" {
		t.Video, face = face, ""
	}
	key := []any{sc.Kind, sc.Title, t.Video, t.Clicks, wav, face}
	return p.cached("scenes", ".mp4", key, func(tmp string) error {
		p.say("compose", sc.ID, "rendering")
		return composeScene(ctx, sc, t, wav, face, tmp)
	})
}
