// Package codex drives Codex through its app-server (section 4 of
// docs/ai-plan.md, "Codex"; docs/ai-p0-results.md): JSON-RPC over the
// harness's stdin and stdout, one message per line and without the
// "jsonrpc" field, with the driver's requests, Codex's notifications, and
// Codex's own requests (questions and approvals) that the driver answers.
// It is a codec over a harness.Pipe: it starts no process and reads no
// file, so every behaviour is tested against recorded transcripts.
//
// What the driver does, by the verified behaviour of Codex 0.174.0:
//
//   - Probe asks initialize, then model/list and account/read; the version
//     is in initialize's user agent.
//   - A session is one thread: thread/start, thread/resume with
//     Options.Resume, or thread/fork with Options.Resume and Fork, each
//     with approvalPolicy never, and every turn/start repeats it with the
//     sandbox off, so the user's own defaults change nothing. thread/resume
//     and thread/fork pass sandbox danger-full-access too; thread/start
//     passes read-only, since with danger-full-access or workspace-write
//     Codex records the directory as a trusted project in the user's own
//     config (sandboxReadOnly). The thread's config carries the dotted
//     keys of SeenConfigKeys only: the injected MCP servers and,
//     provisionally, the feature that lets the model ask questions outside
//     plan mode.
//   - A fork cut before a turn (Options.Cut) is thread/fork, then
//     thread/revert of the new thread before that turn, whose id the fork
//     keeps from its source (verified live with Codex 0.178.0).
//   - A turn's TurnRef is Codex's turn id. item/* notifications map one to
//     one onto items; at turn/completed every item still running ends
//     interrupted, since an interrupted item gets no item/completed.
//   - Messages queued during a turn are held by the driver until
//     turn/completed.
//   - An approval that arrives despite approvalPolicy never is shown with
//     exactly the decisions Codex offers, never answered by the driver, and
//     counted.
//   - A Session is a harness.Reviewer: Review starts review/start on the
//     session's thread, and the review's findings end its turn as the
//     final agent message.
//   - The sub-agents the model spawns run as child threads. The
//     conversation is the session's own thread only: a child's
//     notifications never reach its turns, and its collab calls are
//     subagent items that name the child; a child's transcript is read on
//     demand (Session.AgentTranscript), a child's requests are shown as the
//     session's (agents.go).
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"devtools/internal/ai/harness"
)

// MinVersion is the oldest Codex the driver accepts, and TestedVersion the
// newest it was tested with; a newer one is used and marked provisional.
// Both are the version P0 verified the protocol with; the app-server is
// marked experimental, so an older one is not trusted to speak it.
const (
	MinVersion    = "0.174.0"
	TestedVersion = "0.174.0"
)

// Program is the binary the driver starts, looked up on PATH by the
// spawner.
const Program = "codex"

// The bounds of a probe and a session start, and of the exit. Codex
// answers initialize at once and starts a thread in well under a second
// (P0); a minute leaves room for a slow MCP server and still ends a
// harness that never answers. Codex exits within about 40 ms of stdin EOF
// (P0); exitGrace is how long the driver waits for that before it kills
// the process.
const (
	initTimeout = time.Minute
	exitGrace   = 5 * time.Second
)

// maxModelPages bounds the pages of model/list a probe reads.
const maxModelPages = 16

// Driver is the harness.Driver of Codex. The zero value is not ready; New
// returns one.
type Driver struct {
	// Program is the binary to start; New sets Program.
	Program string
	// Env is the complete environment of the harness; nil lets the
	// spawner use its own. The variables of the injected MCP servers are
	// added to it.
	Env []string
	// ProbeDir is the working directory of a probe; "" lets the spawner
	// choose.
	ProbeDir string
	// ClientVersion is the version initialize reports with the client
	// name devtools; "" is "dev".
	ClientVersion string
	// IDs makes the refs of held messages; New sets harness.RandomIDs,
	// the codec tests harness.CountingIDs.
	IDs harness.IDs
	// Now stamps the events; nil is time.Now.
	Now func() time.Time
	// Debug keeps the unknown messages in a ring as well as counting
	// them; New sets it from DEVTOOLS_AI_DEBUG.
	Debug bool

	// initTimeout and exitGrace replace the constants of the same names
	// when set, for the tests.
	initTimeout, exitGrace time.Duration
}

// New returns the driver of the codex on PATH.
func New() *Driver {
	return &Driver{Program: Program, IDs: harness.RandomIDs(), Debug: harness.Debug()}
}

var _ harness.Driver = (*Driver)(nil)

// Name returns harness.Codex.
func (d *Driver) Name() harness.Name { return harness.Codex }

func (d *Driver) ids() harness.IDs {
	if d.IDs == nil {
		return harness.RandomIDs()
	}
	return d.IDs
}

func (d *Driver) initWait() time.Duration {
	if d.initTimeout > 0 {
		return d.initTimeout
	}
	return initTimeout
}

func (d *Driver) exitWait() time.Duration {
	if d.exitGrace > 0 {
		return d.exitGrace
	}
	return exitGrace
}

func (d *Driver) program() string {
	if d.Program == "" {
		return Program
	}
	return d.Program
}

// Argv returns the command line of the app-server. Everything else goes
// over the protocol: the approval policy and the sandbox on every thread
// and turn (sandboxReadOnly), the MCP servers as dotted config keys.
func Argv(program string) []string { return []string{program, "app-server"} }

func (d *Driver) initializeParams() initializeParams { return clientInitialize(d.ClientVersion) }

// clientInitialize is the initialize of every app-server devtools starts:
// the client devtools at version, "dev" when empty, opted into the
// experimental API as P0 recorded every app-server.
func clientInitialize(version string) initializeParams {
	if version == "" {
		version = defaultClientVersion
	}
	return initializeParams{
		ClientInfo:   clientInfo{Name: clientName, Version: version},
		Capabilities: initializeCapables{ExperimentalAPI: true},
	}
}

// Probe starts the app-server once, asks initialize, model/list and
// account/read, and reports the version, the login and the models with
// their efforts (hidden models left out). A version below MinVersion is
// refused with a *harness.VersionError; one newer than TestedVersion is
// reported with Info.Provisional set. A probe that takes longer than
// initTimeout kills the process and closes its pipes, and so does the end
// of ctx, whatever the probe is waiting for then. Otherwise the
// process is ended by closing its stdin and is given exitGrace to close
// its output and exit; then it is killed, and when another exitGrace
// passes without that (a process it started holds a pipe), the pipes are
// closed. The pipes are closed in the end in every case.
func (d *Driver) Probe(ctx context.Context, sp harness.Spawner) (harness.Info, error) {
	p, err := sp.Start(ctx, Argv(d.program()), d.Env, d.ProbeDir)
	if err != nil {
		return harness.Info{}, err
	}
	defer p.Close()
	// ctx ending kills the harness and closes the pipes as initTimeout
	// does: the spawner kills its process group, but a process a hook
	// started outside that group may hold stdout open, and the read of the
	// answer would then wait for initTimeout, beyond ctx.
	stop := context.AfterFunc(ctx, func() {
		p.Kill()
		p.Close()
	})
	defer stop()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		if r := p.Stderr(); r != nil {
			io.Copy(io.Discard, r)
		}
	}()
	timer := time.AfterFunc(d.initWait(), func() {
		p.Kill()
		p.Close() // a process the harness started may hold its stdout
	})
	info, perr := d.probe(p)
	if !timer.Stop() && perr != nil {
		perr = fmt.Errorf("codex: no answer within %v: %w", d.initWait(), perr)
	} else if perr != nil && ctx.Err() != nil {
		perr = fmt.Errorf("codex: no answer: %w", ctx.Err())
	}
	p.CloseWrite()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		io.Copy(io.Discard, p)
		<-stderrDone
		p.Wait() // the probe has what it needs; how codex exits does not matter
	}()
	endWithin(exited, d.exitWait(), func() { p.Kill() }, p)
	return info, perr
}

// endWithin waits for done, the end of a harness's output and exit, in
// bounded steps: exitGrace for the harness to end by itself, then a kill
// and exitGrace again, then the parent's ends of the pipes are closed,
// which ends the reads a process the harness started, and that outlived
// it, still holds open. Kill does nothing once the harness is reaped, so
// only closing the pipes wakes those reads.
func endWithin(done <-chan struct{}, grace time.Duration, kill func(), p harness.Pipe) {
	if within(done, grace) {
		return
	}
	kill()
	if within(done, grace) {
		return
	}
	p.Close()
	<-done
}

// within waits at most d for done and reports whether it was closed.
func within(done <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// probe is the conversation of a probe, one call at a time.
func (d *Driver) probe(p harness.Pipe) (harness.Info, error) {
	c := &probeConn{p: p, lr: harness.NewLineReader(p, 0)}
	var init initializeResponse
	if err := c.call(methodInitialize, d.initializeParams(), &init); err != nil {
		return harness.Info{}, err
	}
	v, provisional, err := harness.CheckVersion(harness.Codex, init.UserAgent, MinVersion, TestedVersion)
	if err != nil {
		return harness.Info{}, err
	}
	if err := c.notify(methodInitialized); err != nil {
		return harness.Info{}, err
	}
	info := harness.Info{Version: v.String(), Provisional: provisional}
	var cursor *string
	for range maxModelPages {
		var list modelListResponse
		if err := c.call(methodModelList, modelListParams{Cursor: cursor}, &list); err != nil {
			return harness.Info{}, err
		}
		for _, m := range list.Data {
			if m.Hidden {
				continue
			}
			model := harness.Model{ID: m.ID}
			for _, e := range m.Efforts {
				model.Efforts = append(model.Efforts, e.Effort)
			}
			info.Models = append(info.Models, model)
		}
		if list.NextCursor == nil || *list.NextCursor == "" {
			break
		}
		cursor = list.NextCursor
	}
	var account accountReadResponse
	if err := c.call(methodAccountRead, accountReadParams{}, &account); err != nil {
		return harness.Info{}, err
	}
	// A provider that needs no OpenAI login (a local model) counts as
	// logged in.
	info.LoggedIn = account.Account != nil || !account.RequiresOpenaiAuth
	return info, nil
}

// probeConn speaks JSON-RPC one call at a time, for Probe: it writes a
// request and reads until its response, skipping notifications and
// refusing any request of Codex's.
type probeConn struct {
	p    harness.Pipe
	lr   *harness.LineReader
	next int64
}

func (c *probeConn) notify(method string) error {
	line, err := notificationLine(method)
	if err != nil {
		return err
	}
	if _, err := c.p.Write(line); err != nil {
		return fmt.Errorf("codex: writing %s: %w", method, err)
	}
	return nil
}

func (c *probeConn) call(method string, params, result any) error {
	c.next++
	line, err := requestLine(c.next, method, params)
	if err != nil {
		return err
	}
	if _, err := c.p.Write(line); err != nil {
		return fmt.Errorf("codex: writing %s: %w", method, err)
	}
	want := fmt.Sprint(c.next)
	for {
		raw, err := c.lr.Next()
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			continue
		}
		if err != nil {
			return fmt.Errorf("codex: the harness ended before it answered %s: %w", method, err)
		}
		var m rpcMessage
		if json.Unmarshal(raw, &m) != nil || len(m.ID) == 0 {
			continue
		}
		if m.Method != "" {
			if line, err := errorLine(m.ID, codeMethodNotFound, "devtools ai is only probing"); err == nil {
				c.p.Write(line)
			}
			continue
		}
		if string(m.ID) != want {
			continue
		}
		if m.Error != nil {
			return &RPCError{Method: method, Code: m.Error.Code, Message: m.Error.Message}
		}
		if err := json.Unmarshal(m.Result, result); err != nil {
			return fmt.Errorf("codex: the answer to %s: %w", method, err)
		}
		return nil
	}
}

// Start starts a session: it spawns the app-server in o.Cwd, asks
// initialize, starts the thread (thread/start, thread/resume of o.Resume,
// or thread/fork of o.Resume with o.Fork) and returns once Codex has
// answered, with the first Session event emitted. The spawner kills the harness when ctx ends, so ctx must
// last as long as the session. A version below MinVersion ends the
// session and returns a *harness.VersionError.
//
// What the options add (section 3, Injection; section 5):
//
//   - o.MCP becomes dotted mcp_servers keys on thread/start and again on
//     thread/resume, since the thread does not keep them (P0), and the
//     servers' variables go into the app-server's environment, which
//     env_vars passes on by name.
//   - o.Instructions and o.Preamble, rendered by harness.RenderPreamble,
//     become developerInstructions on thread/start, never on
//     thread/resume: a resumed thread has them already, and whether a
//     resend duplicates them is unknown.
//   - o.CatchUp, rendered by harness.RenderCatchUp, goes before the text of
//     the first turn/start.
//   - o.Fork sends thread/fork in place of thread/resume, with the same
//     config, policies and excludeTurns (threadForkParams). The session's
//     id is the new thread's, from the answer; until then it has none, so
//     it never reports o.Resume, the thread it was forked from, which
//     goes on as it was. Fork without Resume fails with
//     harness.ErrForkWithoutResume before the app-server starts.
//   - o.Cut, with o.Fork, sends thread/revert of the new thread before the
//     turn o.Cut.Turn once thread/fork has answered (threadRevertParams;
//     o.Cut.Item is not read, codex cuts at the turn), so that the fork
//     holds only the turns before it; the thread forked from is not
//     touched. The Session event, with the fork's id, comes once the
//     revert has answered. A revert Codex refuses ends the app-server as
//     any failed start does and returns an error wrapping
//     harness.ErrNoCut; the fork Codex made stays in its store, unused. A
//     Cut without a Turn fails with harness.ErrNoCut, and Cut without Fork
//     with harness.ErrCutWithoutFork, before the app-server starts.
//
// o.StrictMCP adds nothing; it has no counterpart in Codex.
func (d *Driver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	if err := o.CheckFork(); err != nil {
		return nil, err
	}
	if o.Cut != nil && o.Cut.Turn == "" {
		return nil, fmt.Errorf("codex: a fork is cut before a turn, and Options.Cut names none: %w", harness.ErrNoCut)
	}
	cfg, err := threadConfig(o.MCP, o.Effort)
	if err != nil {
		return nil, err
	}
	base := d.Env
	if base == nil && hasEnv(o.MCP) {
		base = os.Environ()
	}
	env, err := serverEnv(base, o.MCP)
	if err != nil {
		return nil, err
	}
	p, err := sp.Start(ctx, Argv(d.program()), env, o.Cwd)
	if err != nil {
		return nil, err
	}
	s := newSession(d, p, o)
	ictx, cancel := context.WithTimeout(ctx, d.initWait())
	defer cancel()
	fail := func(err error) (harness.Session, error) {
		s.kill()
		s.Close()
		return nil, err
	}

	raw, err := s.callWait(ictx, methodInitialize, d.initializeParams(), nil)
	if err != nil {
		return fail(err)
	}
	var init initializeResponse
	if err := json.Unmarshal(raw, &init); err != nil {
		return fail(fmt.Errorf("codex: the answer to initialize: %w", err))
	}
	v, provisional, err := harness.CheckVersion(harness.Codex, init.UserAgent, MinVersion, TestedVersion)
	if err != nil {
		return fail(err)
	}
	line, err := notificationLine(methodInitialized)
	if err != nil {
		return fail(err)
	}
	s.mu.Lock()
	s.info.Version = v.String()
	s.enqueue(line)
	s.mu.Unlock()

	method, params := methodThreadStart, any(threadStartParams{
		Cwd: o.Cwd, Model: o.Model, Config: cfg, ApprovalPolicy: approvalNever, Sandbox: sandboxReadOnly,
		DeveloperInstructions: o.StartInstructions(),
	})
	switch {
	case o.Fork:
		method, params = methodThreadFork, threadForkParams{
			ThreadID: o.Resume, Cwd: o.Cwd, Model: o.Model, Config: cfg,
			ApprovalPolicy: approvalNever, Sandbox: sandboxFullAccess, ExcludeTurns: true,
		}
	case o.Resume != "":
		method, params = methodThreadResume, threadResumeParams{
			ThreadID: o.Resume, Cwd: o.Cwd, Model: o.Model, Config: cfg,
			ApprovalPolicy: approvalNever, Sandbox: sandboxFullAccess, ExcludeTurns: true,
		}
	}
	// The Session event goes out on the reader, with mu held, so that it
	// comes before the events of the notifications after it: once the
	// thread's answer is in, or for a cut fork once the revert's is.
	announce := func() {
		info := s.info
		s.started = true
		s.emit(harness.Event{Session: &info})
		if s.status != "" {
			s.emit(harness.Event{Status: &harness.Status{State: s.status, Text: s.statusText}})
		}
		if provisional {
			s.notice(harness.NoticeInfo, harness.NoticeProvisional, v.String())
		}
	}
	var terr error
	_, err = s.callWait(ictx, method, params, func(result json.RawMessage, err error) {
		if err != nil {
			return
		}
		var tr threadResponse
		if err := json.Unmarshal(result, &tr); err != nil || tr.Thread.ID == "" {
			terr = fmt.Errorf("codex: %s answered without a thread: %.200s", method, result)
			return
		}
		s.info.ID = tr.Thread.ID
		if tr.Model != "" {
			s.info.Model = tr.Model
		}
		if s.info.Effort == "" && tr.ReasoningEffort != nil {
			s.info.Effort = *tr.ReasoningEffort
		}
		if tr.Cwd != "" {
			s.info.Cwd = tr.Cwd
		}
		if o.Cut == nil {
			announce()
		}
	})
	if err == nil {
		s.mu.Lock()
		err = terr
		s.mu.Unlock()
	}
	if err != nil {
		return fail(err)
	}
	if o.Cut != nil {
		if err := s.revert(ictx, o.Cut.Turn, announce); err != nil {
			return fail(err)
		}
	}
	return s, nil
}

// revert cuts the thread a thread/fork has just made before the turn
// turn (threadRevertParams), and runs announce on the reader once Codex
// has answered. An error answer, whatever Codex says (a turn the thread
// does not hold among them), wraps harness.ErrNoCut as well as the
// *RPCError; a revert that was not answered (the app-server ended, ctx
// ended) returns that error alone.
func (s *Session) revert(ctx context.Context, turn string, announce func()) error {
	s.mu.Lock()
	thread := s.info.ID
	s.mu.Unlock()
	_, err := s.callWait(ctx, methodThreadRevert, threadRevertParams{ThreadID: thread, BeforeTurnID: turn}, func(_ json.RawMessage, err error) {
		if err == nil {
			announce()
		}
	})
	var rerr *RPCError
	if errors.As(err, &rerr) {
		return fmt.Errorf("codex: the fork cannot be cut before the turn %q: %w: %w", harness.CutUTF8(turn, 80), harness.ErrNoCut, err)
	}
	return err
}

// hasEnv reports whether an MCP server needs variables in the
// app-server's environment.
func hasEnv(servers []harness.MCPServer) bool {
	for _, m := range servers {
		if len(m.Env) > 0 {
			return true
		}
	}
	return false
}
