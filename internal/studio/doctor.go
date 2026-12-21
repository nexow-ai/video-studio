package studio

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Doctor lists what is installed and configured. The bool is false if something
// every video needs is missing.
func Doctor(ctx context.Context) ([]string, bool) {
	api, ok := apiFromEnv(), true
	var out []string
	add := func(good, required bool, name, fix string) {
		mark := "ok      "
		if !good {
			mark, name = "optional", name+": "+fix
			if required {
				mark, ok = "MISSING ", false
			}
		}
		out = append(out, mark+"  "+name)
	}
	has := func(bin string) bool { _, err := exec.LookPath(bin); return err == nil }
	for _, b := range []string{"Xvfb", "ffmpeg", "ffprobe", "xdotool", "claude"} {
		add(has(b), true, b, "install it")
	}
	filters, _ := run(ctx, "ffmpeg", "-hide_banner", "-filters")
	add(strings.Contains(filters, " drawtext "), true, "ffmpeg drawtext", "install an ffmpeg built with libfreetype")
	_, err := chromeBin()
	add(err == nil, false, "Chrome", "needed for web scenes")
	add(has("xterm") && has("script"), false, "xterm", "needed for terminal scenes; sudo apt install xterm")
	add(has("xfwm4") && has("dbus-run-session"), false, "xfwm4", "needed for desktop scenes; sudo apt install xfwm4 dbus")
	_, err = run(ctx, "bwrap", "--ro-bind", "/", "/", "--unshare-pid", "true")
	add(err == nil, false, "bwrap", "needed for terminal and desktop scenes; sudo apt install bubblewrap")
	add(api.ElevenKey != "", true, "ELEVENLABS_API_KEY", "set it in your environment")
	add(api.HiggsKey != "", false, "HF_API_KEY_ID and HF_API_KEY_SECRET", "needed for clips and for generating a presenter")
	return out, ok
}

// Login opens the project's browser profile on your own screen, so you can sign in
// to the app by hand. Recordings then start signed in.
func (p *Project) Login(ctx context.Context) error {
	if p.Config.URL == "" {
		return fmt.Errorf("studio.json has no url to sign in to")
	}
	bin, err := chromeBin()
	if err != nil {
		return err
	}
	unlock, err := p.lock("stage.lock", false)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = run(ctx, bin, p.chromeArgs(p.Config.URL)...)
	return err
}
