package studio

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed prompt.txt
var promptMD string

// claude drives the user's own Claude Code in headless mode. One session covers
// writing and every repair, so Claude remembers what it saw in the app.
type claude struct {
	p       *Project
	session string
}

const reviewSchema = `{"type":"object","required":["approved"],"additionalProperties":false,"properties":{"approved":{"type":"boolean"},"storyboard":` + storyboardSchema + `}}`

func (c *claude) author(ctx context.Context) (Storyboard, error) {
	cfg := c.p.Config
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n# This video\n\nBrief:\n%s\n\n", promptMD, cfg.Brief)
	if cfg.URL != "" {
		fmt.Fprintf(&b, "App address: %s\n", cfg.URL)
	} else {
		b.WriteString("There is no web app, so do not use web scenes.\n")
	}
	if len(cfg.Hosts) > 0 {
		fmt.Fprintf(&b, "Other hosts you may open: %s\n", strings.Join(cfg.Hosts, ", "))
	}
	if cfg.Repo != "" {
		fmt.Fprintf(&b, "Source code of the app, for reference: %s\n", cfg.Repo)
	}
	if _, err := exec.LookPath("xterm"); err != nil {
		b.WriteString("Terminal scenes are not available on this machine.\n")
	}
	if c.p.API.HiggsKey == "" {
		b.WriteString("Clip scenes are not available.\n")
	}
	if c.p.presenterReady() != nil {
		b.WriteString("The presenter is not available: use no presenter scenes and no presenter field.\n")
	} else {
		fmt.Fprintf(&b, "The presenter may speak for at most %.0f seconds in the whole video, counting corner appearances.\n", cfg.Presenter.MaxSeconds)
	}
	prompt := b.String()
	for try := 0; ; try++ {
		var sb Storyboard
		if err := c.ask(ctx, prompt, storyboardSchema, &sb); err != nil {
			return sb, err
		}
		err := c.p.check(sb)
		if err == nil || try == 2 {
			return sb, err
		}
		prompt = "The storyboard breaks these rules. Return a corrected one.\n\n" + err.Error()
	}
}

// review shows Claude how the dry run went. It returns ok, or a new storyboard.
func (c *claude) review(ctx context.Context, reports []sceneReport) (bool, Storyboard, error) {
	b, err := json.MarshalIndent(reports, "", " ")
	if err != nil {
		return false, Storyboard{}, err
	}
	prompt := "The storyboard was performed without narration. There is one screenshot per beat, taken after its actions. " +
		"Read the screenshots. Check that each one shows what its narration says and that nothing is broken, empty or covered.\n\n" + string(b) +
		"\n\nIf every scene ran without an error and looks right, return approved: true and no storyboard. " +
		"Otherwise find the cause, using probe where it helps, and return approved: false with the complete corrected storyboard."
	for try := 0; ; try++ {
		var r struct {
			Approved   bool        `json:"approved"`
			Storyboard *Storyboard `json:"storyboard"`
		}
		if err := c.ask(ctx, prompt, reviewSchema, &r); err != nil {
			return false, Storyboard{}, err
		}
		if r.Approved {
			return true, Storyboard{}, nil
		}
		err := errors.New("approved is false but there is no storyboard")
		if r.Storyboard != nil {
			err = c.p.check(*r.Storyboard)
		}
		if err == nil {
			return false, *r.Storyboard, nil
		}
		if try == 2 {
			return false, Storyboard{}, err
		}
		prompt = "That answer breaks these rules. Return a corrected one.\n\n" + err.Error()
	}
}

func (c *claude) ask(ctx context.Context, prompt, schema string, out any) error {
	bin, err := c.probeCommand()
	if err != nil {
		return err
	}
	args := []string{"-p", "--output-format", "json", "--json-schema", schema,
		"--max-budget-usd", fmt.Sprint(c.p.Config.ClaudeBudgetUSD),
		// Your own hooks, plugins and MCP servers stay out. --bare would too, but it
		// ignores a Claude subscription login.
		"--safe-mode", "--strict-mcp-config",
		"--permission-mode", "dontAsk", "--tools", "Bash,Read,Grep,Glob", "--allowedTools", "Bash(video-studio probe *)",
		"--settings", `{"permissions":{"blockReadsOutsideWorkingDirectories":true,"deny":["Read(**/.env)","Read(**/.env.*)"]}}`}
	if c.p.Config.Repo != "" {
		args = append(args, "--add-dir", c.p.Config.Repo)
	}
	if c.session != "" {
		args = append(args, "--resume", c.session)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.p.API.Claude, args...)
	cmd.Dir = c.p.Dir
	cmd.Env = append(cleanEnv(), "PATH="+bin+":"+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(prompt)
	// Stopping a run also stops the probes that Claude started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var res struct {
		IsError    bool            `json:"is_error"`
		Subtype    string          `json:"subtype"`
		Result     string          `json:"result"`
		Session    string          `json:"session_id"`
		Cost       float64         `json:"total_cost_usd"`
		Structured json.RawMessage `json:"structured_output"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return fmt.Errorf("Claude Code: %w: %s", errors.Join(runErr, err), tail(stderr.String()+stdout.String(), 1000))
	}
	if len(res.Structured) == 0 || string(res.Structured) == "null" {
		return fmt.Errorf("Claude Code gave no storyboard (%s): %s", res.Subtype, tail(res.Result+stderr.String(), 1000))
	}
	if res.Session != "" {
		c.session = res.Session
	}
	c.p.say("claude", "", "answered (about $%.2f so far)", res.Cost)
	return json.Unmarshal(res.Structured, out)
}

// probeCommand returns a folder with this program under the one name Claude may run.
func (c *claude) probeCommand() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := c.p.cache("bin")
	link := filepath.Join(dir, "video-studio")
	os.Remove(link)
	return dir, errors.Join(os.MkdirAll(dir, 0o755), os.Symlink(self, link))
}
