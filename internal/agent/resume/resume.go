// Package resume brings back what a pane ran after a server restart: the
// conversation of a coding agent, or a program that is started again. While
// such a program runs in a pane the server asks its Resumer what it holds
// (Lookup) and saves the answer in state.json with the pane; when the
// restored pane starts, its shell runs the Resumer's Command first.
//
// One Resumer per kind: Claude Code, Codex and devtools ai resume their
// conversation, Neovim is started again without the files it had open. Adding one is a
// file implementing Resumer, its line in resumers and, for a program that
// is not an agent, its rule in Of.
//
// The package imports the standard library and internal/agent only. It
// reads the programs' own files; it runs nothing.
package resume

import (
	"devtools/internal/agent"
)

// Kind is what a pane ran that a restart brings back: the kind of a coding
// agent (agent.Claude, agent.Codex, agent.AI) or a program that is not an
// agent.
type Kind string

// KindNeovim is Neovim.
const KindNeovim Kind = "nvim"

// Resumer is what the server needs to know of one kind.
type Resumer interface {
	// Lookup returns the id of what the process a holds (an agent's
	// conversation), ok false when that is not known (yet). A kind without
	// ids returns "" and ok true. It reads the file system and runs off the
	// server's loop.
	Lookup(a Process) (id string, ok bool)
	// Valid reports whether id has the form of an id of this kind. An id
	// read back from state.json is used only when it is valid: it becomes
	// part of a command line.
	Valid(id string) bool
	// Command is the command that brings back id, a valid id, as its words.
	// It is run by the pane's shell, so the first word is looked up on the
	// PATH the shell's startup files set.
	Command(id string) []string
}

// Process is one process of a pane as the server sees it: what a Resumer
// can go by to find what it holds.
type Process struct {
	Pid  int
	Args []string // its arguments, argv[0] first; nil when unknown
	Cwd  string   // the directory of its pane
	// Start is when it started, as platform.StartTime reads it (a unit of
	// the system's own); 0 when unknown. With Pid it names one process.
	Start int64
}

// resumers are the kinds that can be brought back.
var resumers = map[Kind]Resumer{
	Kind(agent.Claude): Claude{},
	Kind(agent.Codex):  Codex{},
	Kind(agent.AI):     AI{},
	KindNeovim:         Neovim{},
}

// For returns the Resumer of kind k, ok false when k cannot be brought back.
func For(k Kind) (Resumer, bool) {
	r, ok := resumers[k]
	return r, ok
}

// Of returns what of a pane a restart would bring back, and the processes
// of the pane's foreground group that are it. a is the agent the tracker
// sees in the pane: an agent pane is its agent and nothing else. A pane
// without one is Neovim when the leader of its foreground group is an
// interactive Neovim: Neovim started by another program (git's editor,
// sudoedit, a pager) belongs to that program and is not brought back. kind
// is "" when there is nothing.
func Of(a agent.Kind, group []agent.Proc) (Kind, []agent.Proc) {
	if a != "" {
		return Kind(a), agent.Processes(a, group)
	}
	for _, p := range group {
		if p.Pid > 0 && p.Pid == p.Pgid && isNeovim(p) {
			return KindNeovim, []agent.Proc{p}
		}
	}
	return "", nil
}

// isUUID reports whether s is a UUID in its 36-character text form, either
// case.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// argsResumer is a Resumer that can also go by a process's arguments alone
// (FromArgs), when no process holds anything Lookup knows.
type argsResumer interface {
	FromArgs(a Process) (id string, ok bool)
}

// viewResumer is a Resumer whose program can also show what another process
// holds (AI.Viewed).
type viewResumer interface {
	Viewed(a Process) (id string, ok bool)
}

// Viewed is what the processes of one pane show without holding it: the
// first answer of the Resumer's Viewed, "" for a kind without one. The
// caller asks when Find found nothing.
func Viewed(r Resumer, procs []Process) string {
	v, ok := r.(viewResumer)
	if !ok {
		return ""
	}
	for _, p := range procs {
		if id, ok := v.Viewed(p); ok {
			return id
		}
	}
	return ""
}

// Find looks up what the processes of one pane hold: Lookup for each in
// turn, then FromArgs for each, so the arguments of one process (a
// launcher) do not hide what another (the program it started) holds. pid
// is the process the answer is of.
func Find(r Resumer, procs []Process) (id string, pid int, ok bool) {
	for _, p := range procs {
		if id, ok := r.Lookup(p); ok {
			return id, p.Pid, true
		}
	}
	if a, isArgs := r.(argsResumer); isArgs {
		for _, p := range procs {
			if id, ok := a.FromArgs(p); ok {
				return id, p.Pid, true
			}
		}
	}
	return "", 0, false
}
