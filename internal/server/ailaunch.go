package server

import (
	"os"
	"path/filepath"
	"strings"

	"devtools/internal/agent"
	"devtools/internal/agent/resume"
	"devtools/internal/pane"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/server/persist"
	"devtools/internal/session"
)

// ai.launch (capability ai-launch; section 2 of docs/ai-plan.md,
// "Launchers"): a pane that runs a conversation of devtools ai, asked for
// by the spawn tool of another conversation. The server takes nothing of
// the program from the caller: it checks the conversation's id with
// resume.AI and builds the argument vector itself,
//
//	<the devtools executable of the server> ai resume <id>
//
// which starts the pane at once (model.LaunchPane) as the pane's leader,
// with the environment of every pane, DEVTOOLS_AI_STATE (withAIState) and
// the caller's PATH (ai.launch.path, so that the conversation finds the
// harness its caller runs, which no shell's startup file puts on the
// pane's PATH here).
// It is never the dormant path that waits for a display, and never the
// shell: neither the configured shell nor the resume through $SHELL of
// resume.go. A leader host is the one that gets the grace of Pane.Close
// (SIGTERM after 250 ms, SIGKILL after 500 ms; P0), within which its stop
// of the harness fits. The pane keeps the record of the conversation, so a
// restart resumes it like any other (through the shell then). The reply
// comes once the pane object exists; the caller then waits for the host on
// its own endpoint.
//
// Where the pane goes: from a pane of this server (ai.launch.pane, which
// must be the pane the connection was admitted with), a new
// tab of that pane's session or, with placement split, a split of that
// pane, to its right or, where that is too narrow, below it; from outside
// devtools, a new tab in the session of dir, opened when there is none,
// which no window shows. No window switches to the pane: its tab does not
// become current and a split leaves the focus where it was.

// selfExecutable is the file of the running image as the kernel names it,
// for a server that was not told Options.Self; the tests replace it.
var selfExecutable = func() (string, error) {
	if p := platform.RunningExecutable(); p != "" {
		return p, nil
	}
	return os.Executable()
}

// aiExecutable is the devtools a launched conversation runs: the file of
// the running image (Options.Self, else selfExecutable), whose build is
// the one that answers ai.launch and so certainly has `ai resume`. Never
// Options.Program, the profile's link: a profile switched or rolled back
// while the server runs may point it at a build without the command, or
// at nothing. It is "" when the running image is not known, is not an
// absolute path, or is no longer the file the server runs (a store path
// collected, a local build replaced in place), and the server then does
// not launch: the caller starts the conversation headless with its own
// executable.
func (c *core) aiExecutable() string {
	if self := c.s.o.Self; self.Path != "" {
		if !filepath.IsAbs(self.Path) || !runnable(self.Path) {
			return ""
		}
		if self.Ino != 0 {
			if id, err := platform.FileIdentity(self.Path); err != nil || !id.Same(self) {
				return ""
			}
		}
		return self.Path
	}
	if p, err := selfExecutable(); err == nil && filepath.IsAbs(p) && runnable(p) {
		return p
	}
	return ""
}

// runnable reports whether path is a regular file with an execute bit.
func runnable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// canLaunch reports whether the server announces ai-launch: it knows the
// running image (aiExecutable) and the state directory of devtools ai its
// launched panes run with, which the welcome says (proto.Welcome.AIState)
// so that a caller whose conversations are kept elsewhere does not launch.
func (c *core) canLaunch() bool {
	return stateOf(c).aiState != "" && c.aiExecutable() != ""
}

// aiArgv is the argument vector of a launched conversation.
func aiArgv(exe, id string) []string {
	return []string{exe, "ai", "resume", id}
}

// aiLaunch answers ai.launch. Everything that can refuse it is checked
// before the model changes, so a refused launch changes nothing.
func (c *core) aiLaunch(cn *conn, m proto.Msg) (any, *model.Error) {
	var q proto.AILaunch
	if err := decode(m, &q); err != nil {
		return nil, err
	}
	if err := q.Check(); err != nil {
		return nil, invalid(err.Error())
	}
	if !(resume.AI{}).Valid(q.ID) {
		return nil, invalid("conversation " + session.Sanitize(q.ID, 64) + " is not the id of a conversation of devtools ai")
	}
	if !c.canLaunch() {
		return nil, &model.Error{Code: proto.CodeUnsupported, Text: "this server does not know its own program or the state directory of devtools ai and cannot launch a conversation"}
	}
	if q.Pane != "" && q.Pane != cn.pane {
		// Only the pane the hello named, its ancestry checked, is the
		// caller's: no connection places a conversation beside, or in
		// the session of, a pane that is not its own.
		return nil, &model.Error{Code: proto.CodeNoPane, Text: "pane " + session.Sanitize(q.Pane, 32) + " is not the pane of this connection"}
	}
	l := model.Launch{Resume: persist.Resume{Kind: string(agent.AI), ID: q.ID}}
	if q.Pane == "" {
		key, err := existingDir(q.Dir)
		if err != nil {
			return nil, err
		}
		l.Dir = key
	} else {
		caller, ok := c.known.Panes[q.Pane]
		if !ok {
			return nil, &model.Error{Code: proto.CodeNoPane, Text: "pane " + session.Sanitize(q.Pane, 32) + " does not exist"}
		}
		dir, err := optionalDir(q.Dir)
		if err != nil {
			return nil, err
		}
		l.Dir = dir
		if q.Placement == proto.PlacementSplit {
			l.Split, l.Direction = q.Pane, proto.SplitRight
		} else {
			l.Session = caller.Session
		}
	}
	sid, tab, id, r, err := c.model.LaunchPane(l)
	if err != nil && err.Code == proto.CodeLimit && l.Split != "" {
		l.Direction = proto.SplitDown
		if s2, t2, id2, r2, err2 := c.model.LaunchPane(l); err2 == nil {
			sid, tab, id, r, err = s2, t2, id2, r2, nil
		}
	}
	if err != nil {
		return nil, err
	}
	c.s.log.Info("launching a conversation of devtools ai", "pane", id, "session", sid, "conversation", q.ID)
	// The Spawn effect starts the pane within apply (startLaunched), which
	// takes the caller's PATH from here; nothing else runs between.
	c.launchPath = launchPath{pane: id, path: q.Path}
	c.apply(r, true)
	c.launchPath = launchPath{}
	return proto.AILaunchResult{Session: sid, Tab: tab, Pane: id}, nil
}

// launchPath is the PATH of the caller of the ai.launch whose pane is
// being started, for the one step of the loop that starts it.
type launchPath struct {
	pane, path string
}

// startLaunched makes the start of a launched pane (its options po, its
// effect e, which has Launch) run the conversation of e.Resume as the
// pane's leader, with the caller's PATH when the caller gave one. aiLaunch
// checked the id and the executable in the same step of the loop, so
// nothing here falls back to a shell.
func (c *core) startLaunched(po *pane.Options, e model.Effect) {
	po.Argv, po.Arg0 = aiArgv(c.aiExecutable(), e.Resume.ID), ""
	if lp := c.launchPath; lp.pane == e.Pane && lp.path != "" {
		po.Env = withPath(po.Env, lp.path)
	}
}

// withPath returns env with PATH set to path in place of any value it had.
func withPath(env []string, path string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PATH=") {
			out = append(out, kv)
		}
	}
	return append(out, "PATH="+path)
}
