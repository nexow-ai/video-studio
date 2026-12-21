package studio

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Storyboard is storyboard.json: what Claude writes and the user may edit.
type Storyboard struct {
	Title  string  `json:"title"`
	Scenes []Scene `json:"scenes"`
}

type Scene struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // web, terminal, desktop, clip, presenter
	Title     string `json:"title,omitempty"`
	URL       string `json:"url,omitempty"`       // web: first page
	Launch    string `json:"launch,omitempty"`    // desktop: command to start
	Prompt    string `json:"prompt,omitempty"`    // clip: what to generate
	Presenter bool   `json:"presenter,omitempty"` // show the presenter in the corner
	Beats     []Beat `json:"beats"`
}

type Beat struct {
	Say string `json:"say"`
	Do  []Step `json:"do,omitempty"`
}

type Step struct {
	Action  string  `json:"action"`
	Target  string  `json:"target,omitempty"`
	Text    string  `json:"text,omitempty"`
	X       int     `json:"x,omitempty"`
	Y       int     `json:"y,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
}

func (s Scene) recorded() bool { return s.Kind == "web" || s.Kind == "terminal" || s.Kind == "desktop" }

// Coordinates in a storyboard use this grid, which is also the screenshot size.
const gridW, gridH = 1280, 720

var actionsFor = map[string]string{
	"web":      " click double_click hover type key scroll goto wait ",
	"terminal": " run type key wait ",
	"desktop":  " click double_click hover type key scroll wait ",
}

const charsPerSecond = 13 // slightly slow on purpose, so presenter time is not underestimated

func (sb Storyboard) validate(c Config) error {
	var errs []error
	bad := func(where, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", where, fmt.Sprintf(format, a...)))
	}
	if len(sb.Scenes) == 0 || len(sb.Scenes) > 60 {
		bad("storyboard", "needs 1 to 60 scenes, has %d", len(sb.Scenes))
	}
	seen := map[string]bool{}
	presenterChars := 0
	for i, s := range sb.Scenes {
		at := fmt.Sprintf("scene %d (%s)", i+1, s.ID)
		if !ValidName(s.ID) || seen[s.ID] {
			bad(at, "id must be unique, lowercase letters, digits and dashes")
		}
		seen[s.ID] = true
		if len(s.Beats) == 0 {
			bad(at, "needs at least one beat")
		}
		switch s.Kind {
		case "web":
			if !c.allowedHost(s.URL) {
				bad(at, "url %q is not on the project host or in hosts", s.URL)
			}
		case "desktop":
			if s.Launch == "" {
				bad(at, "desktop scenes need launch")
			}
		case "clip":
			if s.Prompt == "" {
				bad(at, "clip scenes need prompt")
			}
		case "terminal", "presenter":
		default:
			bad(at, "unknown kind %q", s.Kind)
		}
		for j, b := range s.Beats {
			at := fmt.Sprintf("%s beat %d", at, j+1)
			n := utf8.RuneCountInString(b.Say)
			if n > 1000 {
				bad(at, "say is %d characters, the limit is 1000", n)
			}
			if s.Kind == "presenter" || s.Presenter {
				presenterChars += n
				if strings.TrimSpace(b.Say) == "" && s.Kind == "presenter" {
					bad(at, "a presenter beat needs say")
				}
			}
			if len(b.Do) > 0 && !s.recorded() {
				bad(at, "%s scenes cannot have actions", s.Kind)
				continue
			}
			for k, st := range b.Do {
				if msg := st.problem(s.Kind, c); msg != "" {
					bad(fmt.Sprintf("%s action %d (%s)", at, k+1, st.Action), "%s", msg)
				}
			}
		}
	}
	if secs := float64(presenterChars) / charsPerSecond; secs > c.Presenter.MaxSeconds {
		bad("storyboard", "the presenter would speak for about %.0f s, over presenter.max_seconds (%.0f)", secs, c.Presenter.MaxSeconds)
	}
	return errors.Join(errs...)
}

func (st Step) problem(kind string, c Config) string {
	if !strings.Contains(actionsFor[kind], " "+st.Action+" ") || st.Action == "" {
		return "not available in " + kind + " scenes; use one of" + strings.TrimRight(actionsFor[kind], " ")
	}
	if st.X < 0 || st.X >= gridW || st.Seconds < 0 || st.Seconds > 60 {
		return fmt.Sprintf("x must be 0-%d and seconds 0-60", gridW-1)
	}
	if st.Action != "scroll" && (st.Y < 0 || st.Y >= gridH) {
		return fmt.Sprintf("y must be 0-%d", gridH-1)
	}
	switch st.Action {
	case "click", "double_click", "hover":
		if kind == "web" && st.Target == "" {
			return "needs target"
		}
	case "type", "key", "run":
		if st.Text == "" {
			return "needs text"
		}
		if strings.ContainsAny(st.Text, "\n\r") {
			return "text must be a single line"
		}
	case "goto":
		if !c.allowedHost(st.Text) {
			return fmt.Sprintf("text %q is not on the project host or in hosts", st.Text)
		}
	case "wait":
		if st.Target == "" && st.Seconds == 0 {
			return "needs target or seconds"
		}
		if st.Target != "" && kind == "desktop" {
			return "desktop scenes can only wait for seconds"
		}
	}
	return ""
}

// storyboardSchema is handed to Claude; validate stays the authority.
const storyboardSchema = `{
"type":"object","required":["title","scenes"],"additionalProperties":false,"properties":{
 "title":{"type":"string"},
 "scenes":{"type":"array","items":{"type":"object","required":["id","kind","beats"],"additionalProperties":false,"properties":{
  "id":{"type":"string"},
  "kind":{"type":"string","enum":["web","terminal","desktop","clip","presenter"]},
  "title":{"type":"string"},"url":{"type":"string"},"launch":{"type":"string"},"prompt":{"type":"string"},"presenter":{"type":"boolean"},
  "beats":{"type":"array","items":{"type":"object","required":["say"],"additionalProperties":false,"properties":{
   "say":{"type":"string"},
   "do":{"type":"array","items":{"type":"object","required":["action"],"additionalProperties":false,"properties":{
    "action":{"type":"string","enum":["click","double_click","hover","type","key","scroll","goto","wait","run"]},
    "target":{"type":"string"},"text":{"type":"string"},"x":{"type":"integer"},"y":{"type":"integer"},"seconds":{"type":"number"}}}}}}}}}}}}`
