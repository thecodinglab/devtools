package cli

// devtools ai: a conversation with Claude Code or Codex in a full-screen
// view (docs/ai-plan.md). In P1 the command runs the conversation's host
// (internal/ai/host) and its view (internal/ai/tui) in one process: the
// host starts the harness, holds the conversation's lock and record, and
// the view draws it on this terminal. When the view ends (ctrl+c, ctrl+d,
// the terminal gone) the host stops and the harness with it; devtools ai
// resume <id> starts a new host of the same conversation later. Attaching
// a second view to a running host, and a host that outlives its terminal,
// are P3.
//
// Both harnesses run with every permission (claude --permission-mode
// bypassPermissions, codex with approval never and the danger-full-access
// sandbox), as section 4 of the plan settles: a conversation can do what
// the user can.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tui"
	"devtools/internal/config"
	"devtools/internal/ui"

	"github.com/spf13/cobra"
)

// aiStartTimeout bounds the start of a host: the lock (two seconds on a
// resume), the record, and the harness's start.
const aiStartTimeout = 60 * time.Second

// aiLogLines bounds the lines of the host's log kept while the view is on
// the screen; they are printed after it.
const aiLogLines = 20

func aiCommand(a *app) *cobra.Command {
	var name, model string
	cmd := &cobra.Command{
		Use:   "ai [--harness claude|codex] [--model MODEL] [prompt]",
		Short: "Talk with Claude Code or Codex in a full-screen view",
		Long: "Start a conversation with Claude Code (the default) or Codex in a full-screen view,\n" +
			"in the current directory. A prompt given is sent as the first message.\n\n" +
			"Both harnesses run with every permission: a conversation can do anything you can.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			h := harness.Name(name)
			if h != harness.Claude && h != harness.Codex {
				return words(ui.AI("no-harness", name))
			}
			if !aiTerminal() {
				return words(ui.Message("notty", "ai"))
			}
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			return a.runAI(host.Options{Harness: h, Model: model, Cwd: cwd}, strings.Join(args, " "))
		},
	}
	cmd.Flags().StringVar(&name, "harness", string(harness.Claude), "the harness: claude or codex")
	cmd.Flags().StringVar(&model, "model", "", "the model (default: the harness's own)")
	cmd.AddCommand(aiResumeCommand(a))
	return cmd
}

func aiResumeCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <id>",
		Short: "Resume a conversation of devtools ai",
		Long: "Resume the conversation with the id, in a new view. When another devtools ai has it\n" +
			"open, resume waits two seconds for it and then says so.",
		Args: usageExactArgs(1, "usage: devtools ai resume <id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if !store.Valid(id) {
				return words(ui.AI("not-an-id", id))
			}
			if !aiTerminal() {
				return words(ui.Message("notty", "ai"))
			}
			return a.runAI(host.Options{ID: id, Resume: true}, "")
		},
	}
}

// aiTerminal reports whether this command has a terminal to draw on.
func aiTerminal() bool {
	return isTerminalFile(terminalIn) && isTerminalFile(terminalOut)
}

// runAI starts a host as o says and shows its conversation on this
// terminal until the view ends; then it stops the host and says how to
// resume.
func (a *app) runAI(o host.Options, prompt string) error {
	logs := &aiLog{}
	o.Log = logs.add
	o.InPane = host.InPane()
	ctx, cancel := context.WithTimeout(context.Background(), aiStartTimeout)
	h, err := host.Start(ctx, o)
	cancel()
	switch {
	case errors.Is(err, host.ErrBusy):
		return words(ui.AI("busy", o.ID))
	case errors.Is(err, host.ErrNoRecord):
		return words(ui.AI("no-record", o.ID))
	case err != nil:
		name := string(o.Harness)
		if name == "" {
			name = string(harness.Claude)
		}
		return words(ui.AI("not-started", name, err.Error()))
	}
	c := h.Conversation()
	snap := c.Snapshot()
	cwd := snap.Session.Cwd
	if cwd == "" {
		cwd = o.Cwd
	}
	cfg, _ := loadConfig()
	tokens, err := aiTokens(cfg.Colors)
	if err != nil {
		tokens = nil // the palette's own colours: a bad line is the server's to report
	}
	res, runErr := tui.Run(context.Background(), tui.Options{
		Conv:   c,
		In:     terminalIn,
		Out:    terminalOut,
		Env:    os.Environ(),
		Tokens: tokens,
		Place:  a.aiPlace(cwd),
		Prompt: prompt,
	})
	h.Stop()
	<-h.Done()
	for _, line := range logs.lines() {
		a.say(line)
	}
	if res.Gone {
		return nil
	}
	if res.Ended {
		a.say(ui.AI("ended"))
	}
	fmt.Fprintln(a.stdout, ui.AI("resume-hint", h.ID()))
	return runErr
}

// aiPlace names where a conversation works, for the status bar: the
// project and worktree when cwd is in one, else the directory with the
// home directory written ~.
func (a *app) aiPlace(cwd string) string {
	if cwd == "" {
		return ""
	}
	if g, err := a.globals(); err == nil {
		if _, project, worktree, err := inferProjectWorktree(g, cwd); err == nil && project != "" {
			if worktree == "" {
				return project
			}
			return project + "/" + worktree
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, err := filepath.Rel(home, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			if rel == "." {
				return "~"
			}
			return "~/" + rel
		}
	}
	return cwd
}

// aiTokens are the colour lines of the config as the theme takes them.
func aiTokens(colors []config.Color) ([]ui.Token, error) {
	tokens := make([]ui.Token, 0, len(colors))
	for _, c := range colors {
		light, err := aiRGB(c.Light)
		if err != nil {
			return nil, fmt.Errorf("line %d: color %s: %v", c.Line, c.Token, err)
		}
		dark, err := aiRGB(c.Dark)
		if err != nil {
			return nil, fmt.Errorf("line %d: color %s: %v", c.Line, c.Token, err)
		}
		tokens = append(tokens, ui.Token{Name: c.Token, Light: light, Dark: dark})
	}
	return tokens, nil
}

// aiRGB parses a colour of the form #rrggbb.
func aiRGB(s string) (uint32, error) {
	if len(s) != 7 || s[0] != '#' {
		return 0, fmt.Errorf("%q is not of the form #rrggbb", s)
	}
	v, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not of the form #rrggbb", s)
	}
	return uint32(v), nil
}

// aiLog keeps the last aiLogLines lines the host logged while the view
// had the screen.
type aiLog struct {
	mu sync.Mutex
	l  []string
}

func (l *aiLog) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.l = append(l.l, fmt.Sprintf(format, args...))
	if len(l.l) > aiLogLines {
		l.l = l.l[len(l.l)-aiLogLines:]
	}
}

func (l *aiLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.l...)
}
