package proto

import (
	"errors"
	"path/filepath"
	"strings"
)

// Launching a conversation of devtools ai in a pane (capability ai-launch,
// section 2 of docs/ai-plan.md, "Launchers"). The spawn tool of a
// conversation asks the server of its machine for a pane that runs a child
// conversation it has written the spec of; the server checks the
// conversation's id, builds the program's argument vector itself
// (devtools ai resume <id>) and starts the pane at once, with the program
// as the pane's leader and not under a shell, and answers once the pane is
// there. The caller then waits for the child's host on its own endpoint.
//
// Placement says where the pane goes. From a pane of the server (Pane set):
// a new tab of that pane's session, or a split of that pane. From outside
// devtools (Pane empty, a one-shot connection without a pane): a new tab in
// the session of Dir, which is opened, and shown by no window, when there is
// none; a split needs a pane. The launched pane takes no focus and its tab
// does not become current, so no window switches to it.

// CapAILaunch: ai.launch. It is the server protocol's capability, not the
// capability of a multiplexer backend of the same name (internal/mux).
const CapAILaunch = "ai-launch"

// TypeAILaunch is the message type of the launch.
const TypeAILaunch = "ai.launch"

// Placements of ai.launch.
const (
	PlacementTab   = "tab"
	PlacementSplit = "split"
)

func init() {
	register(func() Typed { return &AILaunch{} })
}

// MaxLaunchPath bounds AILaunch.Path: a search path of 64 KiB is far longer
// than any shell's, and a path is not a place for anything else.
const MaxLaunchPath = 64 << 10

// AILaunch is ai.launch, a request. ID is the conversation's id (a version 4
// UUID in lower case, which the server checks); it travels as
// "conversation" because "id" is the request's id on the wire. Dir is the
// absolute directory the pane starts in. Pane is the caller's pane, "" for
// a caller outside devtools; it must be the pane the connection's hello
// named and the server admitted.
//
// Path is the caller's PATH, which becomes the launched pane's: the pane's
// leader is the program the server builds, not a shell, so no startup file
// of a shell adds the directories a person put the harnesses in (a launchd
// or systemd service has a PATH of the system's directories only), and
// without it the conversation could not find the harness its caller runs.
// It is only a search path: the program the pane runs is the server's own.
// Empty keeps the PATH of every pane.
type AILaunch struct {
	Dir       string `json:"dir"`
	ID        string `json:"conversation"`
	Placement string `json:"placement"`
	Pane      string `json:"pane,omitempty"`
	Path      string `json:"path,omitempty"`
}

// AILaunchResult is the ok of ai.launch: the session, tab and pane the
// conversation runs in.
type AILaunchResult struct {
	Session string `json:"session"`
	Tab     string `json:"tab"`
	Pane    string `json:"pane"`
}

func (AILaunch) Type() string { return TypeAILaunch }

// Check reports what makes the request invalid before anything is looked
// up: a placement other than tab or split, a split without the caller's
// pane, a Dir that is empty or relative, no conversation, or a Path longer
// than MaxLaunchPath or holding a NUL, which no environment can. The
// conversation's form is the server's to check (internal/agent/resume).
func (q AILaunch) Check() error {
	switch {
	case q.Placement != PlacementTab && q.Placement != PlacementSplit:
		return errors.New("placement must be tab or split")
	case q.Placement == PlacementSplit && q.Pane == "":
		return errors.New("a split needs the caller's pane")
	case q.Dir == "":
		return errors.New("dir is missing")
	case !filepath.IsAbs(q.Dir):
		return errors.New("dir must be an absolute path")
	case q.ID == "":
		return errors.New("conversation is missing")
	case len(q.Path) > MaxLaunchPath:
		return errors.New("path is longer than 64 KiB")
	case strings.ContainsRune(q.Path, 0):
		return errors.New("path holds a NUL")
	}
	return nil
}
