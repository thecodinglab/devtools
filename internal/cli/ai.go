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
// devtools ai resume without an id shows the conversation picker of the
// view (tui.Pick) on this terminal, searching through the index with the
// scopes of the current directory; /resume opens the same picker inside a
// running view, and a pick there ends the view, stops its host and
// resumes the pick here. A devtools conversation picked is resumed; a
// session Claude Code or Codex keeps itself is adopted: a new conversation
// of devtools ai starts whose first segment resumes that session in the
// directory it ran in (host.Options.Adopt).
//
// devtools ai list, search and read (ai_list.go) find and print the
// conversations of this machine, devtools's own and those Claude Code and
// Codex keep themselves, through internal/ai/index; they need no terminal.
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
	"devtools/internal/ai/index"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/tui"
	"devtools/internal/config"
	"devtools/internal/ui"

	"github.com/spf13/cobra"
)

// aiStartTimeout bounds the start of a host: the lock (two seconds on a
// resume), the record, and the harness's start.
const aiStartTimeout = 60 * time.Second

// aiProbeTimeout bounds the probes of the harness picker: each harness is
// started once, through proc, to list its models, and both together end
// within it, a harness that has not answered by then killed.
var aiProbeTimeout = 20 * time.Second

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
	cmd.AddCommand(aiResumeCommand(a), aiListCommand(a), aiSearchCommand(a), aiReadCommand(a), aiMCPCommand(a))
	return cmd
}

func aiResumeCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "resume [id]",
		Short: "Resume a conversation of devtools ai, Claude Code or Codex",
		Long: "Resume the conversation with the id, in a new view. When another devtools ai has it\n" +
			"open, resume waits two seconds for it and then says so.\n\n" +
			"Without an id, choose the conversation in a picker: those of devtools ai and the\n" +
			"sessions Claude Code and Codex keep themselves, searched as you type, in the scope\n" +
			"tab chooses. A session of Claude Code or Codex goes on as a new conversation of\n" +
			"devtools ai, in the directory it ran in.",
		Args: usageMaximumArgs(1, "usage: devtools ai resume [id]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				if !aiTerminal() {
					return words(ui.Message("notty", "ai"))
				}
				return a.aiResumePicked()
			}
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

// aiTerminal reports whether this command has a terminal to draw on. The
// tests of the picker replace it, to run the picker on pipes.
var aiTerminal = func() bool {
	return isTerminalFile(terminalIn) && isTerminalFile(terminalOut)
}

// aiPick shows the conversation picker of devtools ai resume; the tests
// replace it, to run it on pipes with a scripted search.
var aiPick = tui.Pick

// aiResumePicked shows the conversation picker in the current directory
// and resumes, or adopts, the conversation picked; a picker left with esc
// or ctrl+c, or a terminal gone, does nothing.
func (a *app) aiResumePicked() error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ix, err := a.aiIndex()
	if err != nil {
		return err
	}
	scopes, def := aiPickScopes(ix.Roots, cwd)
	home, _ := os.UserHomeDir()
	res, err := aiPick(context.Background(), tui.PickOptions{
		Search:  aiSearch(ix, cwd),
		Scopes:  scopes,
		Default: def,
		Home:    home,
		In:      terminalIn,
		Out:     terminalOut,
		Env:     os.Environ(),
		Tokens:  aiConfigTokens(),
	})
	if err != nil || res.Picked == nil {
		return err
	}
	return a.runAI(aiPicked(*res.Picked), "")
}

// aiPickScopes are the picker's scopes for a caller in cwd under the
// workspace roots: worktree, project and all inside a worktree, directory
// and all outside every project (tui.PickScopes).
func aiPickScopes(roots []string, cwd string) ([]index.ScopeKind, index.ScopeKind) {
	_, inWorktree := index.ResolveScope(roots, cwd, index.ScopeWorktree, "")
	_, inProject := index.ResolveScope(roots, cwd, index.ScopeProject, "")
	return tui.PickScopes(inWorktree == nil, inProject == nil)
}

// aiSearch is the picker's search: the page of index.MaxLimit
// conversations after cursor ("" the first) of the scope, for a caller in
// cwd, that hold the query when it is not blank. Each search is bounded by
// aiListTimeout, besides the index's bounds of each source, and ends when
// the picker cancels it; it returns once the index has ended and reaped
// the `codex app-server` it started.
func aiSearch(ix *index.Index, cwd string) tui.SearchFunc {
	return func(ctx context.Context, query string, scope index.ScopeKind, cursor string) (index.Results, error) {
		ctx, cancel := context.WithTimeout(ctx, aiListTimeout)
		defer cancel()
		return ix.List(ctx, index.Query{Text: query, Scope: index.Scope{Kind: scope}, Cwd: cwd, Limit: index.MaxLimit, Cursor: cursor})
	}
}

// aiPicked is how a conversation picked is started: a devtools
// conversation is resumed; a session of Claude Code or Codex is adopted
// by a new conversation, in the directory it ran in and with its title.
func aiPicked(r index.Result) host.Options {
	name := harness.Claude
	switch r.Ref.Source {
	case index.SourceDevtools:
		return host.Options{ID: r.Ref.ID, Resume: true}
	case index.SourceCodex:
		name = harness.Codex
	}
	return host.Options{Adopt: &host.Adopt{Harness: name, Session: r.Ref.ID, Cwd: r.Cwd, Title: r.Title}}
}

// aiConfigTokens are the colour lines of the config for the theme, none
// when the config or a line cannot be read: a bad line is the server's to
// report.
func aiConfigTokens() []ui.Token {
	cfg, _ := loadConfig()
	tokens, err := aiTokens(cfg.Colors)
	if err != nil {
		return nil
	}
	return tokens
}

// runAI starts a host as o says and shows its conversation on this
// terminal until the view ends; then it stops the host and says how to
// resume. A conversation picked with /resume in the view is started the
// same way next, after the host of the one before has stopped.
func (a *app) runAI(o host.Options, prompt string) error {
	for {
		picked, err := a.runAIOnce(o, prompt)
		if err != nil || picked == nil {
			return err
		}
		o, prompt = aiPicked(*picked), ""
	}
}

// runAIOnce is one host and its view of runAI; it returns the
// conversation picked with /resume, nil when the view ended otherwise.
func (a *app) runAIOnce(o host.Options, prompt string) (*index.Result, error) {
	logs := &aiLog{}
	o.Log = logs.add
	o.InPane = host.InPane()
	// The devtools tools of the harness run in the host, over the index of
	// the config's workspace roots, so that a search's default scope is
	// the conversation's worktree; without an index the host makes its own.
	// A harnesses_list probe still running when the host has ended is
	// cancelled and joined before this returns, so that no harness it
	// started outlives the command.
	if ix, err := a.aiIndex(); err == nil {
		ts := &tools.Tools{Index: ix, Env: o.Env}
		defer ts.Close()
		o.Tools = ts
	}
	ctx, cancel := context.WithTimeout(context.Background(), aiStartTimeout)
	h, err := host.Start(ctx, o)
	cancel()
	name := string(o.Harness)
	if o.Adopt != nil {
		name = string(o.Adopt.Harness)
	}
	if name == "" {
		name = string(harness.Claude)
	}
	var busy *host.BusyError
	switch {
	case errors.As(err, &busy) && busy.ID == "":
		// Another devtools ai is adopting the same session.
		return nil, words(ui.AI("adopting", name))
	case errors.As(err, &busy):
		// The conversation asked for, or the one that holds the session
		// an adoption picked.
		return nil, words(ui.AI("busy", busy.ID))
	case errors.Is(err, host.ErrBusy):
		return nil, words(ui.AI("busy", o.ID))
	case errors.Is(err, host.ErrNoRecord):
		return nil, words(ui.AI("no-record", o.ID))
	case err != nil:
		return nil, words(ui.AI("not-started", name, err.Error()))
	}
	c := h.Conversation()
	snap := c.Snapshot()
	cwd := snap.Session.Cwd
	if cwd == "" {
		cwd = o.Cwd
	}
	view := tui.Options{
		Conv:      c,
		In:        terminalIn,
		Out:       terminalOut,
		Env:       os.Environ(),
		Tokens:    aiConfigTokens(),
		Place:     a.aiPlace(cwd),
		Prompt:    prompt,
		Harnesses: aiHarnesses(o.Env, cwd),
	}
	// /resume searches from the conversation's directory; without an
	// index it says that it cannot search.
	if ix, err := a.aiIndex(); err == nil && cwd != "" {
		view.Search = aiSearch(ix, cwd)
		view.Scopes, view.DefaultScope = aiPickScopes(ix.Roots, cwd)
		view.Home, _ = os.UserHomeDir()
	}
	res, runErr := tui.Run(context.Background(), view)
	h.Stop()
	<-h.Done()
	for _, line := range logs.lines() {
		a.say(line)
	}
	if res.Gone {
		return nil, nil
	}
	if res.Ended {
		a.say(ui.AI("ended"))
	}
	fmt.Fprintln(a.stdout, ui.AI("resume-hint", h.ID()))
	return res.Picked, runErr
}

// aiHarnesses is the view's Options.Harnesses: it probes Claude Code and
// Codex in parallel through tools.ProbeHarnesses, as harnesses_list does,
// in cwd and with env (nil is this process's), the whole bounded by
// aiProbeTimeout. It returns the harnesses it could probe, and the errors
// of the others joined, each naming its harness.
func aiHarnesses(env []string, cwd string) func(ctx context.Context) (map[harness.Name]harness.Info, error) {
	return func(ctx context.Context) (map[harness.Name]harness.Info, error) {
		ctx, cancel := context.WithTimeout(ctx, aiProbeTimeout)
		defer cancel()
		infos, failed := tools.ProbeHarnesses(ctx, env, cwd)
		var errs []error
		for _, name := range []harness.Name{harness.Claude, harness.Codex} {
			errs = append(errs, failed[name])
		}
		return infos, errors.Join(errs...)
	}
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
