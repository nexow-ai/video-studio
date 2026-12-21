package studio

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	c := Config{Brief: "b", URL: "http://app.test:3000/x", Hosts: []string{"docs.test"}}
	c.defaults()
	ok := Scene{ID: "a", Kind: "web", URL: "http://app.test:3000/", Beats: []Beat{{Say: "Hi.", Do: []Step{{Action: "click", Target: "#a"}, {Action: "goto", Text: "https://docs.test/"}}}}}
	if err := (Storyboard{Scenes: []Scene{ok}}).validate(c); err != nil {
		t.Fatal(err)
	}
	with := func(f func(*Scene)) Scene {
		s := ok
		s.Beats = []Beat{{Say: "Hi."}}
		f(&s)
		return s
	}
	for want, s := range map[string]Scene{
		"not on the project host": with(func(s *Scene) { s.URL = "http://app.test/" }), // another port is another app
		"is not on the project":   with(func(s *Scene) { s.Beats[0].Do = []Step{{Action: "goto", Text: "file:///etc/passwd"}} }),
		"not available in web":    with(func(s *Scene) { s.Beats[0].Do = []Step{{Action: "run", Text: "id"}} }),
		"needs target":            with(func(s *Scene) { s.Beats[0].Do = []Step{{Action: "click", X: 5, Y: 5}} }),
		"single line":             with(func(s *Scene) { s.Beats[0].Do = []Step{{Action: "type", Text: "a\nb"}} }),
		"id must be unique":       with(func(s *Scene) { s.ID = "../x" }),
		"presenter would speak":   with(func(s *Scene) { s.Presenter = true; s.Beats[0].Say = strings.Repeat("a", 900) }),
		"unknown kind":            with(func(s *Scene) { s.Kind = "movie" }),
	} {
		if err := (Storyboard{Scenes: []Scene{s}}).validate(c); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestCues(t *testing.T) {
	v := voice{Text: "Hi there. Bye.", Dur: 1.4}
	for i, c := range v.Text {
		v.Chars, v.Starts, v.Ends = append(v.Chars, string(c)), append(v.Starts, float64(i)/10), append(v.Ends, float64(i+1)/10)
	}
	want := "1\n00:01:00,000 --> 00:01:00,900\nHi there.\n\n2\n00:01:01,000 --> 00:01:01,400\nBye.\n\n"
	if got := srt(cues(v, 60)); got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestSplitAt(t *testing.T) {
	for _, c := range []struct {
		dur           float64
		breaks, words []float64
		want          []float64
	}{
		{10, []float64{4}, nil, []float64{0, 10}},
		{28, []float64{0.4, 9, 14, 20}, nil, []float64{0, 14, 28}},
		{28, []float64{0.4}, []float64{6, 12, 16, 27}, []float64{0, 12, 27, 28}},
		{31, nil, nil, []float64{0, 15, 30, 31}},
	} {
		if got := splitAt(c.dur, 15, c.breaks, c.words); !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitAt(%v) = %v, want %v", c.dur, got, c.want)
		}
	}
}

func TestSandboxHidesTheHost(t *testing.T) {
	home, _ := os.UserHomeDir()
	t.Setenv("ELEVENLABS_API_KEY", "leak-me")
	work := t.TempDir()
	argv := sandbox(work, "", "", "sh", "-c", `echo "home:$(ls -A `+home+` 2>/dev/null)"; echo "run:$(ls -A /run/user /run/docker.sock 2>/dev/null)"; env; touch /etc/x 2>/dev/null && echo wrote-etc; touch mine`)
	out, err := run(context.Background(), argv[0], argv[1:]...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "home:\n") || !strings.Contains(out, "run:\n") || strings.Contains(out, "leak-me") || strings.Contains(out, "wrote-etc") {
		t.Errorf("the sandbox can see the host:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(work, "mine")); err != nil {
		t.Error("the scratch home is not writable")
	}
}
