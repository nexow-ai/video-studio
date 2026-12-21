// Command video-studio makes narrated software tutorials: Claude Code writes the
// storyboard, a virtual screen is recorded, ElevenLabs speaks and Higgsfield films.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/nexow-ai/video-studio/internal/studio"
	"github.com/nexow-ai/video-studio/internal/web"
)

const usage = `Usage: video-studio <command>

  new <folder> -brief TEXT [-url URL] [-repo DIR] [-voice ID]   create a project
  login <folder>                 sign in to your app in the project's browser
  make <folder>                  write, record and render the whole video
  render [-redo SCENE] <folder>  render again after editing storyboard.json
  serve [-addr HOST:PORT] [folder]   web page for the projects in a folder
  doctor                         check what is installed
  probe <scene JSON>             perform one scene and describe the screen

API keys come from ELEVENLABS_API_KEY, HF_API_KEY_ID and HF_API_KEY_SECRET.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli(ctx, os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		stop()
		os.Exit(1)
	}
}

func cli(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	switch cmd {
	case "new":
		var c studio.Config
		fs.StringVar(&c.Brief, "brief", "", "")
		fs.StringVar(&c.URL, "url", "", "")
		fs.StringVar(&c.Repo, "repo", "", "")
		fs.StringVar(&c.VoiceID, "voice", "", "")
		dir, err := folder(fs, args)
		if err != nil {
			return err
		}
		p, err := studio.Create(dir, c)
		if err != nil {
			return err
		}
		fmt.Printf("Created %s. Next: video-studio make %s\n", p.Dir, dir)
		return nil
	case "login", "make", "render":
		redo := fs.String("redo", "", "")
		dir, err := folder(fs, args)
		if err != nil {
			return err
		}
		p, err := studio.Open(dir)
		if err != nil {
			return err
		}
		p.Emit = show
		switch cmd {
		case "login":
			fmt.Println("Sign in, then close the browser window.")
			return p.Login(ctx)
		case "make":
			return p.Make(ctx)
		}
		return p.Render(ctx, *redo)
	case "serve":
		addr := fs.String("addr", "127.0.0.1:8777", "")
		if err := fs.Parse(args); err != nil {
			return err
		}
		dir := "projects"
		if fs.NArg() > 0 {
			dir = fs.Arg(0)
		}
		return web.Serve(ctx, *addr, dir, studio.Open)
	case "probe":
		if len(args) != 1 {
			return errors.New("probe needs one argument, the scene as JSON")
		}
		p, err := studio.Open(".")
		if err != nil {
			return err
		}
		res, err := p.Probe(ctx, []byte(args[0]))
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		return enc.Encode(res)
	case "doctor":
		lines, ok := studio.Doctor(ctx)
		fmt.Println(strings.Join(lines, "\n"))
		if !ok {
			return errors.New("something every video needs is missing")
		}
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}

// folder parses flags placed before or after the project folder.
func folder(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	dir := fs.Arg(0)
	if dir == "" {
		return "", fmt.Errorf("%s needs a project folder", fs.Name())
	}
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return dir, nil
}

func show(e studio.Event) {
	mark := " "
	if e.Error {
		mark = "!"
	}
	scene := e.Scene
	if scene != "" {
		scene = " [" + scene + "]"
	}
	fmt.Printf("%s %-9s%s %s\n", mark, e.Stage, scene, e.Message)
}
