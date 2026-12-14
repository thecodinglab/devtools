package cli

// devtools ai: a conversation with Claude Code or Codex in a full-screen
// view (docs/ai-plan.md). The command runs the conversation's host
// (internal/ai/host) and its view (internal/ai/tui) in one process: the
// host starts the harness, holds the conversation's lock and record, and
// the view draws it on this terminal. When the view ends (ctrl+c, ctrl+d)
// the host stops and the harness with it. A harness that ends by itself
// (it crashed, or exited) ends the host, but not the view: it stays, saying
// how the conversation ended, until the user quits it; a SIGTERM, and a
// hangup inside a pane, end it with the host. devtools ai resume <id> starts a
// new host of the same conversation later. When the terminal goes away
// outside a devtools pane (a hangup, or EIO and EOF on the terminal), the
// host goes headless instead: it ends the view, moves the process's
// standard descriptors to its log and goes on until its conversation has
// had nothing to do for its idle time; the command waits for it and prints
// nothing to the terminal that is gone. Inside a pane the pane is closing,
// and the host stops. devtools ai host <id> (ai_host.go) runs a host with
// no view at all.
//
// devtools ai resume <id> of a conversation whose host runs already, in
// another terminal, headless or as ai host, attaches to it instead of
// starting a host: the view talks to that host over its endpoint
// (wire.Remote). Ending such a view (ctrl+c, ctrl+d, the terminal gone)
// only closes its connection; the host goes on, and the command prints
// how to resume. A host that ends while it is viewed leaves the view open,
// saying so, until the user quits it. A conversation whose host has no endpoint (its socket path would be too
// long) cannot be attached to and is reported open elsewhere.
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
// devtools ai search-answer, hidden (ai_list.go), is the answer of this
// machine to the search of another, which the server runs.
//
// Both harnesses run with every permission (claude --permission-mode
// bypassPermissions, codex with approval never and the danger-full-access
// sandbox on every turn), as section 4 of the plan settles: a conversation
// can do what the user can.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	aiconv "devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/host"
	"devtools/internal/ai/index"
	"devtools/internal/ai/peers"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tools"
	"devtools/internal/ai/tui"
	"devtools/internal/ai/wire"
	"devtools/internal/backend"
	"devtools/internal/config"
	"devtools/internal/devgit"
	"devtools/internal/mux"
	"devtools/internal/platform"
	"devtools/internal/proto"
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

// aiAttachTimeout bounds the opening of a view of a running host: the
// connection, the hello, ai.watch and the snapshot, which a live host
// answers at once.
const aiAttachTimeout = 10 * time.Second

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
			aiCleanupDue()
			return a.runAI(host.Options{Harness: h, Model: model, Cwd: cwd}, strings.Join(args, " "))
		},
	}
	cmd.Flags().StringVar(&name, "harness", string(harness.Claude), "the harness: claude or codex")
	cmd.Flags().StringVar(&model, "model", "", "the model (default: the harness's own)")
	cmd.AddCommand(aiResumeCommand(a), aiListCommand(a), aiSearchCommand(a), aiReadCommand(a), aiArchiveCommand(a), aiUnarchiveCommand(a), aiCleanupCommand(a), aiMCPCommand(a), aiHostCommand(a), aiSearchAnswerCommand(a))
	return cmd
}

func aiResumeCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "resume [id]",
		Short: "Resume a conversation of devtools ai, Claude Code or Codex",
		Long: "Resume the conversation with the id, in a new view. When it is running already, in\n" +
			"another terminal or without one, the view attaches to it, and closing the view leaves\n" +
			"it running. When another devtools ai has it open and cannot be attached to, resume\n" +
			"waits two seconds for it and then says so.\n\n" +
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
				aiCleanupDue()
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

// aiView shows a conversation on the terminal; the tests replace it, to
// run the view on pipes.
var aiView = tui.Run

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
		Archive: aiArchiver(ix.Dir),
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
// and all outside every project, and machines after all when the config
// has machine lines (tui.PickScopes). A config that does not read has
// none: the commands that need it say why themselves.
func aiPickScopes(roots []string, cwd string) ([]index.ScopeKind, index.ScopeKind) {
	_, inWorktree := index.ResolveScope(roots, cwd, index.ScopeWorktree, "")
	_, inProject := index.ResolveScope(roots, cwd, index.ScopeProject, "")
	cfg, err := loadConfig()
	return tui.PickScopes(inWorktree == nil, inProject == nil, err == nil && len(cfg.Machines) > 0)
}

// aiSearch is the picker's search: the page of index.MaxLimit
// conversations after cursor ("" the first) of the scope, for a caller in
// cwd, that hold the query when it is not blank. Each search is bounded by
// aiListTimeout, besides the index's bounds of each source, and ends when
// the picker cancels it; it returns once the index has ended and reaped
// the `codex app-server` it started. The machines scope asks the machines
// of the config too (aiSearchMachines).
func aiSearch(ix *index.Index, cwd string) tui.SearchFunc {
	return func(ctx context.Context, query string, scope index.ScopeKind, cursor string, archived bool) (index.Results, error) {
		ctx, cancel := context.WithTimeout(ctx, aiListTimeout)
		defer cancel()
		q := index.Query{Text: query, Scope: index.Scope{Kind: scope}, Cwd: cwd, Limit: index.MaxLimit, Cursor: cursor, Archived: archiveFilter(archived)}
		if scope == index.ScopeMachines && archived {
			// The archive is this machine's: another machine answers from
			// its history, so the machines scope of the archive is all.
			q.Scope.Kind = index.ScopeAll
		}
		if q.Scope.Kind == index.ScopeMachines {
			return aiSearchMachines(ctx, ix, q)
		}
		return ix.List(ctx, q)
	}
}

// aiSearchMachines is the search of the picker's machines scope: this
// machine's index in the all scope and, at the same time, the machines of
// the config's machine lines, read at each search, each with the same
// query and cursor, merged into one page (index.Merge). The picker runs
// under a view, so no dial logs in (aiPeers with login false): a machine
// without an open shared connection is skipped as login, and nothing of
// ssh ever prompts over the view. The notices are those of every machine
// skipped first, then this machine's, then those of the sources of the
// others, each named by its machine (index.Notice.Machine).
func aiSearchMachines(ctx context.Context, ix *index.Index, q index.Query) (index.Results, error) {
	ask := proto.AISearch{Text: q.Text, Limit: q.Limit, Cursor: q.Cursor}
	if err := ask.Check(); err != nil {
		return index.Results{}, errors.New(ui.AI("bad-search", err.Error()))
	}
	var (
		answers []peers.Answer
		peerErr error
		asked   = make(chan struct{})
	)
	go func() {
		defer close(asked)
		answers, peerErr = aiPeers(false)(ctx, ask)
	}()
	res, err := ix.List(ctx, q)
	<-asked
	switch {
	case err != nil:
		return index.Results{}, err
	case peerErr != nil:
		return index.Results{}, peerErr
	}
	return aiMachinesPage(q.Limit, q.Cursor, res, answers), nil
}

// aiMachinesPage merges this machine's page local with the pages the
// machines answered after cursor, at limit, with the notices of
// aiSearchMachines.
func aiMachinesPage(limit int, cursor string, local index.Results, answers []peers.Answer) index.Results {
	pages := []index.Results{local}
	var skipped, remote []index.Notice
	for _, a := range answers {
		if !a.Searched() {
			skipped = append(skipped, index.Notice{Machine: a.Machine, Kind: index.NoticeSkipped, Reason: string(a.Reason), Detail: a.Skipped})
			continue
		}
		for _, n := range a.Result.Notices {
			n.Machine = a.Machine
			remote = append(remote, n)
		}
		pages = append(pages, a.Result)
	}
	merged := index.Merge(limit, cursor, pages...)
	merged.Notices = append(append(skipped, local.Notices...), remote...)
	return merged
}

// aiPeers returns the asking of the machines of the config's machine
// lines for one page, read from the config at each call so that a line
// added since is asked: none without machine lines, and the config's
// error when it does not read. login says whether a dial may start a new
// ssh login, which may prompt: only when a person runs a command in the
// foreground, never under a view or for a tool of a conversation.
func aiPeers(login bool) func(ctx context.Context, q proto.AISearch) ([]peers.Answer, error) {
	return func(ctx context.Context, q proto.AISearch) ([]peers.Answer, error) {
		cfg, err := loadConfig()
		if err != nil {
			return nil, err
		}
		var machines []string
		for _, m := range cfg.Machines {
			machines = append(machines, m.Name)
		}
		if len(machines) == 0 {
			return nil, nil
		}
		return peers.Search(ctx, peers.Options{Dialer: aiPeerDialer(), Machines: machines, Login: login}, q), nil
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
// resume, or, when the terminal went away outside a pane, waits for the
// headless host to end. A conversation picked with /resume in the view is
// started the same way next, after the host of the one before has stopped.
func (a *app) runAI(o host.Options, prompt string) error {
	for {
		var picked *index.Result
		attached := false
		var err error
		if socket, ok := aiLive(o); ok {
			picked, attached, err = a.runAIRemote(o.ID, socket)
		}
		if !attached {
			picked, err = a.runAIOnce(o, prompt)
			// Another devtools ai started the host meanwhile, after the
			// look above and before the wait for the lock ended: once it
			// takes views, this one attaches to it rather than say busy.
			var busy aiBusyError
			if errors.As(err, &busy) {
				if socket, ok := aiLive(o); ok {
					if got, ok, rerr := a.runAIRemote(o.ID, socket); ok {
						picked, err = got, rerr
					}
				}
			}
		}
		if err != nil || picked == nil {
			return err
		}
		o, prompt = aiPicked(*picked), ""
	}
}

// aiLive returns the endpoint of the host that runs the conversation o
// resumes, when one runs and has an endpoint (store.Dir.Live); a new
// conversation and an adoption have none.
func aiLive(o host.Options) (string, bool) {
	if !o.Resume || o.ID == "" || o.Adopt != nil {
		return "", false
	}
	d := o.Dir
	if d.Root() == "" {
		var err error
		if d, err = store.Resolve(); err != nil {
			return "", false
		}
	}
	return d.Live(o.ID)
}

// runAIRemote shows the conversation id of the host whose endpoint is
// socket on this terminal (wire.Remote) until the view ends, and returns
// the conversation picked with /resume, nil when none was. attached is
// false when the view could not be opened, the host having ended or begun
// to stop meanwhile: the caller then starts a host as when none ran.
//
// Ending the view closes the connection only: the host goes on, and the
// command says so and how to resume, unless the terminal is gone. A host
// that ends while it is viewed leaves the view open, saying how the
// conversation ended, until the user quits; the command then says that it
// has ended, or, when the connection broke without the host saying so
// (tui.Result.Lost), that it was lost and the conversation may go on. A
// hangup or a SIGTERM ends the view as a
// terminal that is gone does; inside a pane the view still reports the
// conversation's status (OSC 7501) and its title, as every view does, so
// the pane is an agent of the kind ai.
func (a *app) runAIRemote(id, socket string) (picked *index.Result, attached bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), aiAttachTimeout)
	r, err := wire.DialConversation(ctx, socket)
	cancel()
	if err != nil {
		return nil, false, nil
	}
	defer r.Close()
	viewCtx, endView := context.WithCancel(context.Background())
	defer endView()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(sigs)
	var hungUp atomic.Bool
	go func() {
		select {
		case s := <-sigs:
			hungUp.Store(s == syscall.SIGHUP)
			endView()
		case <-viewCtx.Done():
		}
	}()
	snap := r.Snapshot()
	cwd := snap.Session.Cwd
	view := tui.Options{
		Conv:      r,
		In:        terminalIn,
		Out:       terminalOut,
		Env:       os.Environ(),
		Tokens:    aiConfigTokens(),
		Place:     a.aiPlace(cwd),
		Harnesses: aiHarnesses(nil, cwd),
	}
	if ix, err := a.aiIndex(); err == nil && cwd != "" {
		view.Search = aiSearch(ix, cwd)
		view.Archive = aiArchiver(ix.Dir)
		view.Scopes, view.DefaultScope = aiPickScopes(ix.Roots, cwd)
		view.Home, _ = os.UserHomeDir()
	}
	aiSidebar(&view, store.Dir{})
	aiImages(&view, os.Environ(), store.Dir{})
	res, runErr := aiView(viewCtx, view)
	r.Close()
	if res.Gone || hungUp.Load() {
		return nil, true, nil
	}
	switch {
	case res.Lost:
		a.say(ui.AI("lost", id))
	case res.Ended:
		a.say(ui.AI("ended"))
	default:
		a.say(ui.AI("goes-on", id))
	}
	fmt.Fprintln(a.stdout, ui.AI("resume-hint", id))
	return res.Picked, true, runErr
}

// runAIOnce is one host and its view of runAI; it returns the
// conversation picked with /resume, nil when the view ended otherwise or
// the host went headless and has ended since.
func (a *app) runAIOnce(o host.Options, prompt string) (*index.Result, error) {
	logs := &aiLog{}
	o.Log = logs.add
	o.InPane = host.InPane()
	o.Register = aiRegister(o.InPane)
	o.Launchers = a.aiLaunchers()
	// Each turn begun from idle starts from a snapshot of the worktree,
	// the base of the diff of what the turn changed.
	o.Snapshot = devgit.SnapshotTop
	// A hangup outside a pane makes the host go headless: it ends the view
	// through viewCtx and waits, bounded, for tui.Run to return, so that
	// nothing draws on standard output once it points at the log.
	viewCtx, endView := context.WithCancel(context.Background())
	defer endView()
	viewDone := make(chan struct{})
	o.OnHeadless = func(ctx context.Context) {
		endView()
		select {
		case <-viewDone:
		case <-ctx.Done():
		}
	}
	// A SIGTERM stops the host, and so does a hangup inside a pane; the
	// view, which stays open once its conversation has ended until the
	// user quits, ends with them. A hangup outside a pane makes the host
	// go headless instead, which ends the view through OnHeadless. One
	// subscription takes them, from before anything else, and hands each
	// to the host as well (Options.Signals): one that comes before the
	// host starts waits for it, and cuts its start short as any signal
	// during the start does, instead of reaching the view alone while the
	// host starts its harness and waits through the handshake.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	relayDone := make(chan struct{})
	defer close(relayDone)
	var stopped atomic.Bool
	o.Signals = aiRelaySignals(sigs, o.InPane, func() {
		stopped.Store(true)
		endView()
	}, relayDone)
	defer a.aiTools(&o)()
	h, err := aiStart(o)
	if err != nil {
		return nil, err
	}
	// The terminal went away while the host started: the host has gone
	// headless, its standard output is the log, and no view is shown.
	select {
	case <-h.Headless():
		<-h.Done()
		return nil, nil
	default:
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
		view.Archive = aiArchiver(ix.Dir)
		view.Scopes, view.DefaultScope = aiPickScopes(ix.Roots, cwd)
		view.Home, _ = os.UserHomeDir()
	}
	aiSidebar(&view, o.Dir)
	aiImages(&view, os.Environ(), o.Dir)
	res, runErr := aiView(viewCtx, view)
	close(viewDone)
	// The terminal is gone outside a pane: the view may have seen its EIO
	// or EOF before the hangup's signal reached the host, so the host is
	// told here too, and once headless it is waited for. Nothing is
	// printed: the terminal is gone, and standard output is the log.
	headless := false
	select {
	case <-h.Headless():
		headless = true
	default:
		headless = res.Gone && !o.InPane
	}
	if headless {
		h.GoHeadless()
		<-h.Done()
		return nil, nil
	}
	h.Stop()
	<-h.Done()
	for _, line := range logs.lines() {
		a.say(line)
	}
	if res.Gone {
		return nil, nil
	}
	if res.Ended || stopped.Load() {
		a.say(ui.AI("ended"))
	}
	fmt.Fprintln(a.stdout, ui.AI("resume-hint", h.ID()))
	return res.Picked, runErr
}

// aiRelaySignals hands every signal of in to the channel it returns, the
// host's (host.Options.Signals), which holds as many as the host's own
// subscription would and drops one more as signal.Notify does, and calls
// stop for a SIGTERM, and for a hangup when inPane, so that the view ends
// with the host; a hangup outside a pane is the host's alone, which goes
// headless. It relays until done is closed, past the view's end: a host
// gone headless still takes a SIGTERM.
func aiRelaySignals(in <-chan os.Signal, inPane bool, stop func(), done <-chan struct{}) <-chan os.Signal {
	out := make(chan os.Signal, 4)
	go func() {
		for {
			select {
			case s := <-in:
				select {
				case out <- s:
				default:
				}
				if s == syscall.SIGTERM || inPane {
					stop()
				}
			case <-done:
				return
			}
		}
	}()
	return out
}

// aiSidebar gives a view its children sidebar: the live children of its
// conversation, and of every child it shows in place, from the records of
// the state directory d (the resolved one when d is zero), and their
// attach over each child's endpoint. A state directory that cannot be
// resolved leaves the view without a sidebar.
func aiSidebar(view *tui.Options, d store.Dir) {
	if d.Root() == "" {
		var err error
		if d, err = store.Resolve(); err != nil {
			return
		}
	}
	view.Children = aiChildren(d)
	view.Attach = aiAttach(d)
}

// aiImages lets a view attach images from the clipboard (ctrl+v): the
// clipboard of the desktop env names (platform.SystemClipboard), and the
// images directory of the state directory d (the resolved one when d is
// zero) for an image it holds, which becomes a file of its own there
// (store.Dir.SaveImage). Without a clipboard ctrl+v says that none can be
// read here, and without a state directory it says so of an image; a
// pasted path of an image is attached all the same. It also tells the
// view whether it runs inside a devtools pane (host.InPane), where images
// are drawn in half blocks unless the pane's server passes them on
// (aiPaneGraphics).
func aiImages(view *tui.Options, env []string, d store.Dir) {
	view.InPane = host.InPane()
	view.PaneGraphics = view.InPane && aiPaneGraphics(env)
	src, err := platform.SystemClipboard(env)
	if err != nil {
		return
	}
	view.Clipboard = src
	if d.Root() == "" {
		if d, err = store.Resolve(); err != nil {
			return
		}
	}
	view.SaveImage = d.SaveImage
}

// aiPaneGraphicsWait bounds the hello of aiPaneGraphics: the view waits
// for it before it starts.
var aiPaneGraphicsWait = time.Second

// aiPaneGraphics reports whether the devtools server of env (the pane's,
// by its DEVTOOLS_SOCKET) passes the images of its panes on to its
// windows: its welcome lists proto.CapGraphics. It is one one-shot hello
// (backend.ServerCaps, as CanLaunch says it for ai-launch), bounded by
// aiPaneGraphicsWait; a server that does not answer within it, refuses,
// is not there or is older than the capability leaves it false, and the
// view then draws its images in half blocks as before. An older server
// answers the kitty graphics query from its engine all the same, which is
// why the welcome, not the query, decides.
func aiPaneGraphics(env []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), aiPaneGraphicsWait)
	defer cancel()
	caps, err := backend.ServerCaps(ctx, env, version)
	return err == nil && slices.Contains(caps, proto.CapGraphics)
}

// aiChildren lists the live children of a conversation for the sidebar
// (store.Dir.LiveChildren): each one's harness, last status and title
// from its record. Each poll reads only the run files and the records of
// live hosts, within the store's bounds, and stops with ctx's error once
// ctx is done, looking at it before each file it reads; none of those
// reads blocks on a foreign file.
func aiChildren(d store.Dir) tui.ChildrenFunc {
	return func(ctx context.Context, parent string) ([]tui.Child, error) {
		live, err := d.LiveChildren(ctx, parent)
		if err != nil {
			return nil, err
		}
		out := make([]tui.Child, 0, len(live))
		for _, c := range live {
			r := c.Record
			kid := tui.Child{ID: r.ID, Status: aiconv.Status(r.StatusLast), Title: r.Title}
			if last, ok := r.Last(); ok {
				kid.Harness = last.Harness
			}
			out = append(out, kid)
		}
		return out, nil
	}
}

// aiAttach opens the conversation of a child for the sidebar: a remote
// conversation over the endpoint of its live host (store.Dir.Live,
// wire.DialConversation), bounded by ctx and by aiAttachTimeout. A child
// whose host has gone, or has no endpoint, cannot be opened.
func aiAttach(d store.Dir) tui.AttachFunc {
	return func(ctx context.Context, id string) (aiconv.Conversation, error) {
		socket, ok := d.Live(id)
		if !ok {
			return nil, errors.New(ui.AI("not-attachable", id))
		}
		ctx, cancel := context.WithTimeout(ctx, aiAttachTimeout)
		defer cancel()
		r, err := wire.DialConversation(ctx, socket)
		if err != nil {
			return nil, err
		}
		return r, nil
	}
}

// aiTools gives the host of o the devtools tools of its harness, run in
// the host over the index of the config's workspace roots, so that a
// search's default scope is the conversation's worktree; without an index
// the host makes its own. A spawn tries o.Launchers before the headless
// launcher, under the limits of the config's ai-spawn line, which o.Limits
// holds too. The function it returns is deferred by the caller until the
// host has ended: it cancels and joins a harnesses_list probe still
// running, so that no harness it started outlives the command.
func (a *app) aiTools(o *host.Options) (closeTools func()) {
	o.Limits = aiLimits()
	ix, err := a.aiIndex()
	if err != nil {
		return func() {}
	}
	launchers := o.Launchers
	ts := &tools.Tools{
		Index: ix, Env: o.Env, Dir: o.Dir, Limits: o.Limits,
		Launchers: func() []spawn.Launcher { return launchers },
		// conversations_search with machines: no login, as nobody may be
		// at the terminal to answer ssh while the model calls it.
		Peers: aiPeers(false),
	}
	o.Tools = ts
	return ts.Close
}

// aiLimits are the limits on spawned conversations of this machine with
// the config's ai-spawn line in place; a config that cannot be read gives
// the defaults, as the commands that need it say why themselves.
func aiLimits() spawn.Limits {
	cfg, err := loadConfig()
	if err != nil {
		return spawn.Current(nil)
	}
	return spawn.Current(cfg.AISpawn)
}

// aiStart starts a host as o says, within aiStartTimeout, and words the
// errors of its start for the person.
func aiStart(o host.Options) (*host.Host, error) {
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
	case errors.As(err, &busy) && busy.ID == o.ID:
		return nil, aiBusy(o)
	case errors.As(err, &busy):
		// The conversation that holds the session an adoption picked.
		return nil, words(ui.AI("busy", busy.ID))
	case errors.Is(err, host.ErrBusy):
		return nil, aiBusy(o)
	case errors.Is(err, host.ErrNoRecord):
		return nil, words(ui.AI("no-record", o.ID))
	case err != nil:
		return nil, words(ui.AI("not-started", name, err.Error()))
	}
	return h, nil
}

// aiBusy words the refusal of the conversation o resumes, open in
// another devtools ai after the wait for its lock: one whose host runs
// without an endpoint cannot be attached to, and is said to be so;
// another is open elsewhere, a host that may be about to stop or that
// started after the look for an endpoint.
func aiBusy(o host.Options) error {
	d := o.Dir
	if d.Root() == "" {
		d, _ = store.Resolve()
	}
	if d.Root() != "" {
		if r, ok := d.LiveRun(o.ID); ok && r.Socket == "" {
			return words(ui.AI("busy-no-endpoint", o.ID))
		}
	}
	return aiBusyError{words(ui.AI("busy", o.ID))}
}

// aiBusyError is the refusal of a conversation open elsewhere whose host
// may have an endpoint by now: runAI looks for it once more.
type aiBusyError struct{ error }

func (e aiBusyError) Unwrap() error { return e.error }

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

// aiMuxLauncher is a multiplexer as a launcher of spawned conversations
// (spawn.Launcher; section 6 of docs/ai-plan.md, "mux" and "CLI"): the
// adapter of mux.Multiplexer.Launch, here because internal/ai may not
// import mux or backend (import rule 14). It opens its backend late, as
// cmd.work does: when a conversation spawns, with the environment and
// config of that moment, never when devtools ai starts, so that devtools
// ai itself needs no multiplexer. A backend without ai-launch (herdr), a
// devtools server that is not running, does not announce it or whose
// panes keep their conversations in another state directory than the
// spawner's, a tmux older than 3.2, and a multiplexer that cannot be
// selected at all are not ready, and the spawn goes on to the next
// launcher (aiLaunchers) before anything is written; *mux.ErrUnsupported
// becomes spawn.ErrUnsupported.
type aiMuxLauncher struct {
	open  func() (mux.Multiplexer, error)
	label string // the Name before Ready has found a backend ready

	mu sync.Mutex
	m  mux.Multiplexer // the backend Ready found ready, which Launch uses
}

// aiRegister is the socket of the devtools server a host registers its
// conversation with (host.Options.Register): the server of this machine,
// for a host outside a devtools pane, unless DEVTOOLS_AI_REGISTER is 0.
// Inside a pane, or when the socket's path cannot be made, it is "" and
// nothing registers. Whether a server runs there is the host's to find
// out, again and again: one may start after the conversation.
func aiRegister(inPane bool) string {
	if inPane || os.Getenv(host.EnvRegister) == "0" {
		return ""
	}
	path, err := proto.SocketPath()
	if err != nil {
		return ""
	}
	return path
}

// aiLaunchers are the launchers of this command's spawned conversations
// before the headless one, in the order of mux.AILaunchOrder (section 2
// of docs/ai-plan.md, "Launchers"), which spawn.Choose tries them in:
//
//  1. the backend asked first wherever the spawner runs, the devtools
//     server of the machine: from a devtools pane it opens a tab of that
//     pane's session or a split beside it, from anywhere else (a tmux or
//     herdr pane included) a tab of a session of the directory;
//  2. the multiplexer the command would select now (selectMultiplexer),
//     when that is another one: tmux inside tmux, or with tmux as the
//     backend, opens a window of its own (P6a-1), and herdr has no
//     ai-launch.
//
// So a devtools server too old for ai-launch, one of another state
// directory, or none running leaves the spawn to tmux, and either one not
// ready to the headless launcher. The selection of ordinary commands is
// not changed by any of it.
func (a *app) aiLaunchers() []spawn.Launcher {
	return []spawn.Launcher{a.aiFirstLauncher(), a.aiSelectedLauncher()}
}

// aiFirstLauncher is the first of aiLaunchers, its backend opened without
// selecting it (openBackendNow).
func (a *app) aiFirstLauncher() *aiMuxLauncher {
	first := mux.AILaunchOrder("")[0]
	return &aiMuxLauncher{label: string(first), open: func() (mux.Multiplexer, error) {
		return a.openBackendNow(first)
	}}
}

// aiSelectedLauncher is the second of aiLaunchers: the backend that
// selectMultiplexer chooses now, unless mux.AILaunchOrder has it first,
// which the first launcher has asked already; then it is not ready, as
// spawn.ErrUnsupported, and asks nothing more.
func (a *app) aiSelectedLauncher() *aiMuxLauncher {
	return &aiMuxLauncher{label: "multiplexer", open: func() (mux.Multiplexer, error) {
		m, _, err := a.selectMultiplexer()
		if err != nil {
			return nil, err
		}
		if order := mux.AILaunchOrder(m.Name()); len(order) < 2 {
			return nil, fmt.Errorf("%w: %s is the launcher before this one", spawn.ErrUnsupported, m.Name())
		}
		return m, nil
	}}
}

var _ spawn.Launcher = (*aiMuxLauncher)(nil)

// Name is the backend's name once Ready has found it ready (devtools or
// tmux), else the launcher's label.
func (l *aiMuxLauncher) Name() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m != nil {
		return string(l.m.Name())
	}
	return l.label
}

// Ready opens the backend, and is nil when it has ai-launch
// and its server announces it now for the state directory d (CanLaunch, a
// hello and nothing more).
func (l *aiMuxLauncher) Ready(ctx context.Context, d store.Dir) error {
	m, err := l.open()
	if err != nil {
		return err
	}
	if err := mux.Need(m, mux.CapAILaunch); err != nil {
		return aiLaunchError(err)
	}
	if err := m.CanLaunch(ctx, d.Root()); err != nil {
		return aiLaunchError(err)
	}
	l.mu.Lock()
	l.m = m
	l.mu.Unlock()
	return nil
}

// Launch opens the conversation's pane through the backend Ready found
// ready, or one opened now when Ready was not asked, placed where says
// (aiMuxPlacement).
func (l *aiMuxLauncher) Launch(ctx context.Context, d store.Dir, dir, id string, where spawn.Placement) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	l.mu.Lock()
	m := l.m
	l.mu.Unlock()
	if m == nil {
		var err error
		if m, err = l.open(); err != nil {
			return "", err
		}
	}
	p, err := aiMuxPlacement(where)
	if err != nil {
		return "", err
	}
	pane, err := m.Launch(ctx, dir, id, p, d.Root())
	return pane, aiLaunchError(err)
}

// aiMuxPlacement is the placement of mux for a placement of a spawn, here
// since internal/ai may not import mux (import rule 14): a tab, a split,
// or a tab in the session of the conversation's worktree. A placement it
// does not know is an error, and nothing is launched for it.
func aiMuxPlacement(where spawn.Placement) (mux.Placement, error) {
	switch where {
	case spawn.PlacementTab:
		return mux.PlacementTab, nil
	case spawn.PlacementSplit:
		return mux.PlacementSplit, nil
	case spawn.PlacementWorktree:
		return mux.PlacementWorktree, nil
	}
	return "", fmt.Errorf("spawn: no placement %q", where)
}

// aiLaunchError is err with *mux.ErrUnsupported turned into
// spawn.ErrUnsupported, keeping its text.
func aiLaunchError(err error) error {
	var u *mux.ErrUnsupported
	if errors.As(err, &u) {
		return fmt.Errorf("%w: %v", spawn.ErrUnsupported, u)
	}
	return err
}
