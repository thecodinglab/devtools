// Package claude drives Claude Code through its stream-json and control
// protocol (section 4 of docs/ai-plan.md, "Claude"; docs/ai-p0-results.md):
// NDJSON frames in both directions over the harness's stdin and stdout,
// with control_request and control_response frames for initialize,
// interrupt, set_model and the harness's own can_use_tool and elicitation
// requests. It is a codec over a harness.Pipe: it starts no process, so every
// behaviour is tested against recorded transcripts, and it reads no file but
// the transcripts claude keeps of the agents it ran, when a view asks for one
// (Session.AgentTranscript, transcripts.go), and the file of a session it
// forks cut before a message (harness.Options.Cut, cut.go), for the record
// the fork resumes at.
//
// What the driver does, by the verified behaviour of Claude Code 2.1.336:
//
//   - Probe and the session's first SessionInfo come from the answer to
//     initialize (claude_code_version, pid, models, commands). system/init
//     arrives at the start of every turn, never at startup, and only
//     updates the SessionInfo.
//   - Every user message carries a uuid the driver makes, which is its
//     TurnRef. A turn is done when its uuid is listed in a result's
//     user_message_uuids: one result can cover several messages, and a
//     message steered in while text streams becomes the next turn instead.
//     Which written message the next turn runs is the one whose
//     command_lifecycle "started" comes after the result.
//   - Queued messages are held by the driver and written only after the
//     running turn's result, since claude takes in anything written to
//     stdin mid-turn.
//   - Every start passes --permission-mode bypassPermissions explicitly; an
//     approval that arrives anyway is shown with the options claude offers,
//     never answered by the driver, and counted.
//   - A fork (Options.Fork) is --resume with --fork-session, and its new id
//     comes in the system/init of its first turn. A fork cut before a
//     message (Options.Cut) adds --resume-session-at with the uuid of the
//     message before it, which Start reads from the session's file before
//     claude starts (cut.go); Claude Code 2.1.348 verified it live.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// MinVersion is the oldest Claude Code the driver accepts, and
// TestedVersion the newest it was tested with; a newer one is used and
// marked provisional. Both are the version P0 verified the protocol with.
const (
	MinVersion    = "2.1.336"
	TestedVersion = "2.1.336"
)

// Program is the binary the driver starts, looked up on PATH by the
// spawner.
const Program = "claude"

// The bounds of a probe and a session start. Claude answers initialize in
// about 0.25 s after the user's SessionStart hooks have run (P0); a minute
// leaves room for slow hooks and still ends a harness that never answers.
// Claude exits within milliseconds of stdin EOF; exitGrace is how long the
// driver waits for that before it kills the process.
const (
	initTimeout = time.Minute
	exitGrace   = 5 * time.Second
)

// Driver is the harness.Driver of Claude Code. The zero value is not
// ready; New returns one.
type Driver struct {
	// Program is the binary to start; New sets Program.
	Program string
	// Env is the complete environment of the harness; nil lets the
	// spawner use its own.
	Env []string
	// ProbeDir is the working directory of a probe; "" lets the spawner
	// choose. A probe runs the user's SessionStart hooks there.
	ProbeDir string
	// IDs makes the request ids and the uuids of user messages; New sets
	// harness.RandomIDs, the codec tests harness.CountingIDs.
	IDs harness.IDs
	// Now stamps the events; nil is time.Now.
	Now func() time.Time
	// Debug keeps the unknown frames in a ring as well as counting them;
	// New sets it from DEVTOOLS_AI_DEBUG.
	Debug bool
	// ConfigDir is claude's configuration directory, under whose projects
	// directory claude keeps a session's transcripts of its agents
	// (Session.AgentTranscript). "" finds it as claude does: the
	// CLAUDE_CONFIG_DIR of claude's environment, else ~/.claude. The
	// tests set it, so that they never read the developer's own files.
	ConfigDir string

	// initTimeout and exitGrace replace the constants of the same names
	// when set, for the tests.
	initTimeout, exitGrace time.Duration
}

// New returns the driver of the claude on PATH.
func New() *Driver {
	return &Driver{Program: Program, IDs: harness.RandomIDs(), Debug: harness.Debug()}
}

var _ harness.Driver = (*Driver)(nil)

// Name returns harness.Claude.
func (d *Driver) Name() harness.Name { return harness.Claude }

func (d *Driver) ids() harness.IDs {
	if d.IDs == nil {
		return harness.RandomIDs()
	}
	return d.IDs
}

// configDir returns claude's configuration directory for a claude started
// with the environment env: ConfigDir, else env's CLAUDE_CONFIG_DIR (the
// last one, as a process reads its environment), else .claude in the
// user's home, "" when there is no home.
func (d *Driver) configDir(env []string) string {
	if d.ConfigDir != "" {
		return d.ConfigDir
	}
	for _, kv := range slices.Backward(env) {
		if v, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
			if v != "" {
				return v
			}
			break
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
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

// Probe starts claude once, asks initialize, and reports the version, the
// login and the models. A version below MinVersion is refused with a
// *harness.VersionError; one newer than TestedVersion is reported with
// Info.Provisional set. The process is killed, and its pipes are closed,
// when it has not answered initialize within initTimeout, and when ctx
// ends, whatever the probe is waiting for then. Otherwise it is
// ended by closing its stdin, killed when it has not closed its output and
// exited exitGrace later, and when another exitGrace passes without that
// (a process it started holds a pipe), the pipes are closed. The pipes are
// closed in the end in every case.
func (d *Driver) Probe(ctx context.Context, sp harness.Spawner) (harness.Info, error) {
	p, err := sp.Start(ctx, Argv(d.program(), harness.Options{}, Paths{}), d.Env, d.ProbeDir)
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
	init, perr := probeInitialize(p, d.ids()())
	if !timer.Stop() && perr != nil {
		perr = fmt.Errorf("claude: no answer to initialize within %v: %w", d.initWait(), perr)
	} else if perr != nil && ctx.Err() != nil {
		perr = fmt.Errorf("claude: no answer to initialize: %w", ctx.Err())
	}
	p.CloseWrite()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		io.Copy(io.Discard, p)
		<-stderrDone
		p.Wait() // the probe has what it needs; how claude exits does not matter
	}()
	endWithin(exited, d.exitWait(), func() { p.Kill() }, p)
	if perr != nil {
		return harness.Info{}, perr
	}
	_, provisional, err := harness.CheckVersion(harness.Claude, init.Version, MinVersion, TestedVersion)
	if err != nil {
		return harness.Info{}, err
	}
	return harness.Info{
		Version:     init.Version,
		LoggedIn:    init.loggedIn(),
		Models:      init.models(),
		Provisional: provisional,
	}, nil
}

// endWithin waits for done, the end of a harness's output and exit, in
// bounded steps: grace for the harness to end by itself, then a kill and
// grace again, then the parent's ends of the pipes are closed, which ends
// the reads a process the harness started, and that outlived it, still
// holds open. Kill does nothing once the harness is reaped, so only
// closing the pipes wakes those reads.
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

// probeInitialize writes initialize and reads stdout until its answer;
// every other frame before it (the SessionStart hooks) is skipped.
func probeInitialize(p harness.Pipe, id string) (initResponse, error) {
	line, err := controlRequestLine(id, "initialize", nil)
	if err != nil {
		return initResponse{}, err
	}
	if _, err := p.Write(line); err != nil {
		return initResponse{}, fmt.Errorf("claude: writing initialize: %w", err)
	}
	lr := harness.NewLineReader(p, 0)
	for {
		raw, err := lr.Next()
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			continue
		}
		if err != nil {
			return initResponse{}, fmt.Errorf("claude: the harness ended before it answered initialize: %w", err)
		}
		var f controlResponseFrame
		if json.Unmarshal(raw, &f) != nil || f.Type != "control_response" || f.Response.RequestID != id {
			continue
		}
		return parseInitialize(f.Response)
	}
}

// Start starts a session: it spawns claude in o.Cwd, asks initialize and
// returns once claude has answered, with the first Session event emitted.
// The spawner kills the harness when ctx ends, so ctx must last as long as
// the session. A version below MinVersion ends the session and returns a
// *harness.VersionError.
//
// What the options add (section 3, Injection; section 5):
//
//   - o.Instructions and o.Preamble, rendered by harness.RenderPreamble,
//     go into a file o.Files writes, passed as --append-system-prompt-file,
//     for a new session only: claude keeps the system prompt of a
//     session's first request and ignores another on --resume (P0).
//
//   - o.MCP goes into a --mcp-config file o.Files writes, on every start
//     and every resume, since a resume starts the servers again; the
//     servers' env, the credential among it, is in that file only.
//     MCP_TOOL_TIMEOUT in claude's environment is the longest ToolTimeout
//     of the servers.
//
//   - Claude's environment, d.Env or this process's when it is nil, gets
//     CLAUDE_CODE_ENABLE_TODO_TOOLS=true unless it sets that variable
//     (Env): without it claude 2.1.336 offers no checklist tool to a
//     current model.
//
//   - o.CatchUp, rendered by harness.RenderCatchUp, goes before the text of
//     the first message the session writes that is not a slash command.
//
//   - o.Effort goes on the command line as --effort (Argv). An effort
//     efforts does not list fails before claude starts, as it does
//     in SetModel: claude would warn of it and run its default, while the
//     session reported the effort it was given.
//
//   - o.Fork adds --fork-session after --resume (Argv). The session then
//     reports no id until the system/init of its first turn gives the new
//     one, so that the id it reports is never o.Resume, the session it
//     was forked from, which goes on as it was. Fork without Resume fails
//     with harness.ErrForkWithoutResume before claude starts.
//
//   - o.Cut, with o.Fork, adds --resume-session-at after --fork-session
//     (Argv), with the uuid of the last user or assistant record before
//     the message o.Cut.Item in the session file of o.Resume, which Start
//     reads before claude starts (cutAt; o.Cut.Turn is not read, claude
//     cuts at the message). The fork holds the session up to that record
//     and reports its new id as a plain fork does. A message the file does
//     not hold, a file that cannot be read, and a message with none before
//     it fail with an error wrapping harness.ErrNoCut, and no claude
//     starts; so does Cut without Fork, with harness.ErrCutWithoutFork.
//     The session forked from is only read.
//
// A session that needs a file fails before claude starts when o.Files is
// nil or cannot write it.
func (d *Driver) Start(ctx context.Context, sp harness.Spawner, o harness.Options) (harness.Session, error) {
	if err := o.CheckFork(); err != nil {
		return nil, err
	}
	if err := checkEffort(o.Effort); err != nil {
		return nil, err
	}
	env := d.Env
	if env == nil {
		env = os.Environ()
	}
	env = Env(env, o.MCP)
	var at string
	if o.Cut != nil {
		var err error
		if at, err = cutAt(ctx, d.configDir(env), o.Cwd, o.Resume, o.Cut.Item); err != nil {
			return nil, err
		}
	}
	paths, err := writeFiles(o)
	if err != nil {
		return nil, err
	}
	paths.ResumeAt = at
	p, err := sp.Start(ctx, Argv(d.program(), o, paths), env, o.Cwd)
	if err != nil {
		return nil, err
	}
	s := newSession(d, p, o, d.configDir(env))
	ictx, cancel := context.WithTimeout(ctx, d.initWait())
	defer cancel()
	if _, err := s.control(ictx, s.initID, "initialize", nil, nil); err != nil {
		s.kill()
		return nil, err
	}
	s.mu.Lock()
	verr := s.versionErr
	s.mu.Unlock()
	if verr != nil {
		s.kill()
		return nil, verr
	}
	return s, nil
}
