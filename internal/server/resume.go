package server

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/agent"
	"devtools/internal/agent/resume"
	"devtools/internal/pane"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/server/persist"
)

// Resuming an agent after a restart (3.9; internal/agent/resume), or
// starting Neovim again. A pane whose saved record names an agent
// conversation, or Neovim, starts its shell as
//
//	<shell> -i -c '<prelude><agent command> || true; exec <shell> -l'
//
// so the shell's startup files set PATH and the environment first, the
// agent runs in its own process group in the foreground (an interactive
// shell has job control) where the trackers find it, and when it ends the
// pane is a fresh interactive login shell of the same process. The prelude
// runs direnv's hook when the startup files installed it: the hook runs
// before a prompt, and a -c shell draws none.
//
// Neither the agent nor the hook failing may end the shell before its exec:
// startup files can turn errexit on (set -e, setopt err_exit), and a shell
// that ends with a status closes its pane (events.go). A command left of
// ||, or the condition of an if, does not trip errexit in sh, bash or zsh;
// fish has no errexit and reads || from 3.0 on.
//
// The command is put together from words this package quotes; a word it
// cannot quote for every shell, an agent without a Resumer or an id that is
// not one of its ids leaves the pane a plain shell.

// resumeFor is the Resumer of a kind; the tests replace it.
var resumeFor = resume.For

// resumeArgv returns the argument vector of a pane's login shell, the
// program shell, that first resumes r.
func resumeArgv(shell string, r *persist.Resume) ([]string, bool) {
	if shell == "" || r == nil {
		return nil, false
	}
	res, ok := resumeFor(resume.Kind(r.Kind))
	if !ok || !res.Valid(r.ID) {
		return nil, false
	}
	cmd, ok := shellWords(res.Command(r.ID))
	if !ok {
		return nil, false
	}
	exec, ok := shellWords([]string{shell, "-l"})
	if !ok {
		return nil, false
	}
	script := direnvPrelude(shell) + cmd + " || true; exec " + exec
	return []string{shell, "-i", "-c", script}, true
}

// direnvPrelude runs direnv's hook, when the shell's startup files defined
// it, for the shells direnv has a hook for.
func direnvPrelude(shell string) string {
	switch filepath.Base(shell) {
	case "zsh", "bash":
		return "if typeset -f _direnv_hook >/dev/null 2>&1; then _direnv_hook || true; fi; "
	case "fish":
		return "functions -q __direnv_export_eval; and __direnv_export_eval; "
	}
	return ""
}

// shellWords joins words into one command line that sh, bash, zsh and fish
// all read as those words. A word of only safe characters stays as it is
// (so a command name can still be an alias or function of the shell); any
// other is put in single quotes. A word holding a single quote, a
// backslash or a control character, and an empty word, cannot be written
// for all of them: ok is false.
func shellWords(words []string) (string, bool) {
	if len(words) == 0 {
		return "", false
	}
	out := make([]string, len(words))
	for i, w := range words {
		if w == "" || strings.ContainsAny(w, `'\`) {
			return "", false
		}
		plain := true
		for j := 0; j < len(w); j++ {
			c := w[j]
			if c < 0x20 || c == 0x7f {
				return "", false
			}
			if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_./=:,+@%", c) >= 0) {
				plain = false
			}
		}
		if plain {
			out[i] = w
		} else {
			out[i] = "'" + w + "'"
		}
	}
	return strings.Join(out, " "), true
}

// resumeRefresh is how often the conversation of a running agent is looked
// up again while the agent does something: a conversation can change under
// the same process (/clear), which draws. The last lookup comes this long
// after the last thing it did.
var resumeRefresh = 5 * time.Second

// resumeGrace is how long a record handed to a start stays saved without
// the resumed agent being found again; then it is dropped, so a
// conversation that cannot be resumed is not tried at every restart.
var resumeGrace = 30 * time.Second

// startResumed makes the start of a pane (its options po, its effect e)
// resume e.Resume. The pane's shell must be $SHELL (Options.Shell nil): a
// configured shell is started as configured, with its own arguments, and
// not resumed. Whatever is not resumed has its record dropped.
func (c *core) startResumed(po *pane.Options, e model.Effect) {
	r := *e.Resume
	argv, ok := []string(nil), false
	if len(c.s.o.Shell) == 0 {
		argv, ok = resumeArgv(po.Argv[0], &r)
	}
	if !ok {
		c.s.log.Warn("the agent of the pane is not resumed", "pane", e.Pane, "kind", r.Kind)
		if c.model.DropHanded(e.Pane, r) {
			c.unsaved()
		}
		return
	}
	c.s.log.Info("resuming the agent of the pane", "pane", e.Pane, "kind", r.Kind, "conversation", r.ID)
	po.Argv = argv
	c.after(resumeGrace, func(c *core) {
		if c.model.DropHanded(e.Pane, r) {
			c.s.log.Info("the resumed agent was not seen; its conversation is not resumed again", "pane", e.Pane)
			c.unsaved()
		}
	})
}

// resumeWatch is what the server knows of what one pane runs that a
// restart brings back: an agent's conversation, or Neovim. It belongs to
// the loop.
type resumeWatch struct {
	kind     resume.Kind
	res      resume.Resumer   // the Resumer of kind
	procs    []resume.Process // the processes of the latest poll that are of kind, without Cwd and Start
	seen     []int            // their pids
	pid      int              // the process id is of; 0 while none was found
	id       string           // what was recorded with SetResume ("" for a kind without ids)
	recorded bool             // id was recorded
	shows    string           // the conversation the pane shows, run by it or not (proto.Agent.Conversation)
	at       time.Time        // when the last lookup started
	running  bool             // a lookup runs on its goroutine
	again    bool             // one more was asked for meanwhile
	waits    bool             // a lookup is due resumeRefresh after it was asked for
	stirred  bool             // a poll came since
}

// procStart reads the start time of a process (resume.Process.Start); the
// tests replace it.
var procStart = platform.StartTime

// lookUpConversation keeps the saved record of what a pane runs up to date,
// from one poll of its foreground group: when the pane runs something that
// can be brought back (resume.Of), what it holds is looked up off the loop
// at most once per resumeRefresh, and at once when its process changed; and
// once more after the last poll, since the polls come as the program draws,
// and it may write what Lookup reads after that.
// What was found is recorded with Core.SetResume; a process that holds
// nothing known has the record of an earlier process cleared, and so has a
// pane that runs something else now, or nothing (Neovim quit; an agent
// that ends is cleared by apply). A lookup whose processes are no longer
// the pane's when it ends counts for nothing, and another one starts.
func (st *crossState) lookUpConversation(core Core, pane string, group []agent.Proc) {
	kind, found := resume.Of(st.agents.Kind(pane), group)
	if w := st.resumes[pane]; w != nil && w.kind != kind {
		st.forgetConversation(core, pane)
	}
	res, ok := resumeFor(kind)
	if !ok {
		return
	}
	if _, isAI := res.(resume.AI); isAI {
		res = resume.AI{State: st.aiState}
	}
	var procs []resume.Process
	var pids []int
	for _, p := range found {
		if p.Pid > 0 {
			procs = append(procs, resume.Process{Pid: p.Pid, Args: p.Args})
			pids = append(pids, p.Pid)
		}
	}
	if len(pids) == 0 {
		return
	}
	w := st.resumes[pane]
	if w == nil {
		w = &resumeWatch{kind: kind}
		st.resumes[pane] = w
	}
	w.res, w.procs, w.seen = res, procs, pids
	now := agentClock()
	moved := w.pid != 0 && !slices.Contains(pids, w.pid)
	if w.at.IsZero() || now.Sub(w.at) >= resumeRefresh || moved {
		st.startLookup(core, pane, w)
	}
	w.stirred = true
	st.lookUpLater(core, pane, w)
}

// lookUpLater has one lookup follow resumeRefresh from now, and another one
// after it while polls came meanwhile.
func (st *crossState) lookUpLater(core Core, pane string, w *resumeWatch) {
	if w.waits || !w.stirred {
		return
	}
	w.waits, w.stirred = true, false
	core.After(resumeRefresh, func(core Core) {
		if st.resumes[pane] != w {
			return
		}
		w.waits = false
		st.startLookup(core, pane, w)
		st.lookUpLater(core, pane, w)
	})
}

// startLookup looks up what the processes of the latest poll hold, or notes
// that another lookup is to follow the one that runs.
func (st *crossState) startLookup(core Core, pane string, w *resumeWatch) {
	if w.running {
		w.again = true
		return
	}
	w.again = false
	res, pids, procs := w.res, w.seen, placed(core, pane, w.procs)
	w.running, w.at = true, agentClock()
	go func() {
		procs := started(procs)
		id, pid, ok := resume.Find(res, procs)
		shows := id
		if !ok {
			shows = resume.Viewed(res, procs)
		}
		core.Post(func(core Core) {
			w.running = false
			if st.resumes[pane] != w {
				return // the pane went, or what it runs ended or changed, meanwhile
			}
			if !slices.Equal(w.seen, pids) {
				st.startLookup(core, pane, w) // about processes that are not the pane's now
				return
			}
			w.found(core, pane, pids, id, pid, ok)
			w.showing(core, pane, shows)
			if w.again && st.resumes[pane] == w {
				st.startLookup(core, pane, w)
			}
		})
	}()
}

// found records what a lookup of the processes pids of the pane found.
func (w *resumeWatch) found(core Core, pane string, pids []int, id string, pid int, ok bool) {
	switch {
	case ok:
		// Recorded again for a new process even when it holds the
		// same: a record handed to its start (the pane started
		// again) is its own then, and the grace does not drop it.
		if !w.recorded || id != w.id || pid != w.pid {
			w.id, w.recorded = id, true
			core.SetResume(pane, string(w.kind), id)
		}
		w.pid = pid
	case w.pid != 0 && !slices.Contains(pids, w.pid):
		// Another process now: what the one before held is not
		// this one's.
		w.pid, w.id, w.recorded = 0, "", false
		core.SetResume(pane, "", "")
	}
}

// showing puts the conversation the pane shows into the pane's agent, ""
// while none is known. Only one of devtools ai is told: the ids of Claude
// Code and Codex are not conversations another program could open.
func (w *resumeWatch) showing(core Core, pane, conv string) {
	if w.kind != resume.Kind(agent.AI) || conv == w.shows {
		return
	}
	w.shows = conv
	for _, a := range core.State().Agents {
		if a.Pane == pane && a.Kind == proto.AgentAI {
			a.Conversation = conv
			core.PutAgent(pane, a)
			return
		}
	}
}

// placed returns procs with the directory of the pane as their Cwd.
func placed(core Core, pane string, procs []resume.Process) []resume.Process {
	cwd := paneCwd(core, pane)
	out := slices.Clone(procs)
	for i := range out {
		out[i].Cwd = cwd
	}
	return out
}

// started returns procs with their start times; it reads the process
// table, off the loop.
func started(procs []resume.Process) []resume.Process {
	for i := range procs {
		procs[i].Start, _ = procStart(procs[i].Pid)
	}
	return procs
}

// finalLookup bounds the lookups of settleConversations, inside the second
// the stop gives the loop to hand over the state (stateWait).
const finalLookup = 300 * time.Millisecond

// BeforeFinalSave brings the saved records of what the panes run up to
// date before the stop's save (FinalObserver).
func (agentObserver) BeforeFinalSave(core Core) {
	stateOf(core).settleConversations(core, finalLookup)
}

// settleConversations looks up once more, at once, what every watched pane
// holds, so that the stop's save has it. Between two lookups lies
// resumeRefresh: a conversation whose program the first poll saw before it
// wrote what Lookup reads (the run file of devtools ai, written once its
// host has the conversation) would otherwise be saved without its record
// by a stop within that time, and its pane would come back a plain shell.
// The lookups run in parallel for at most wait; one that has not answered
// by then counts for nothing.
func (st *crossState) settleConversations(core Core, wait time.Duration) {
	type answer struct {
		pane string
		w    *resumeWatch
		id   string
		pid  int
		ok   bool
	}
	answers := make(chan answer, len(st.resumes))
	n := 0
	for pane, w := range st.resumes {
		if w.res == nil || len(w.procs) == 0 {
			continue
		}
		n++
		res, procs := w.res, placed(core, pane, w.procs)
		go func() {
			id, pid, ok := resume.Find(res, started(procs))
			answers <- answer{pane, w, id, pid, ok}
		}()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for ; n > 0; n-- {
		select {
		case a := <-answers:
			if st.resumes[a.pane] == a.w {
				a.w.found(core, a.pane, a.w.seen, a.id, a.pid, a.ok)
			}
		case <-timer.C:
			return
		}
	}
}

// aiStateDir is the state directory of devtools ai for a server of o, the
// directory the hosts in its panes keep their run files in: the
// environment the panes inherit decides it as it decides theirs,
// DEVTOOLS_AI_STATE when that is an absolute path, else (unset or empty)
// <state>/ai; ""
// when the server has no state directory (a test's), and nothing is
// resumed then.
func aiStateDir(o Options) string {
	for i := len(o.Env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(o.Env[i], proto.EnvAIState+"="); ok {
			if v == "" {
				break // set empty is unset, to the hosts as here (store.Resolve)
			}
			if filepath.IsAbs(v) {
				return filepath.Clean(v)
			}
			return "" // the hosts refuse a relative one: they run nowhere to be found
		}
	}
	if o.StateDir == "" {
		return ""
	}
	return filepath.Join(o.StateDir, "ai")
}

// withAIState returns the environment of a pane with DEVTOOLS_AI_STATE set
// to dir, the state directory of devtools ai the server looks in for the
// run files of its hosts (aiStateDir), in place of any value env had; env
// as it is when dir is "". A pane's environment is an allow-list that
// leaves out XDG_STATE_HOME and DEVTOOLS_AI_STATE (internal/pane), so
// without it a devtools ai in a pane could keep its run file where the
// server never looks, and its conversation would not be resumed after a
// restart.
func withAIState(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, proto.EnvAIState+"=") {
			out = append(out, kv)
		}
	}
	return append(out, proto.EnvAIState+"="+dir)
}

// paneCwd is the directory of a pane, "" when it is gone.
func paneCwd(core Core, pane string) string {
	for _, p := range core.State().Panes {
		if p.ID == pane {
			return p.Cwd
		}
	}
	return ""
}

// forgetConversation clears the saved record of a pane that no longer runs
// what it was of: its shell is plain again after a restart.
func (st *crossState) forgetConversation(core Core, pane string) {
	delete(st.resumes, pane)
	core.SetResume(pane, "", "")
}
