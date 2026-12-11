package proto

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

// The status of a conversation of devtools ai that runs outside devtools
// (capability ai-hosts; section 2 of docs/ai-plan.md, the table "What
// works where", row "Status in the hub", and section 6, "Status"). A host
// in a devtools pane is an agent of its pane and is reported by the
// pane's tracker; a host outside devtools has no pane, so it tells the
// server of its machine itself, with ai.host on a one-shot connection it
// keeps open (pinging within two ping intervals, as every connection
// must), each time its title, directory, harness or status change.
//
// The server keeps one record per conversation, AIHost, keyed by the
// conversation's id, in the state as the kind KindAIHost (Snapshot.Hosts,
// a change of kind aihost in a delta), for as long as the connection that
// registered it lasts. The records are never saved and do not keep the
// machine awake: the host holds its own lock. A connection that does not
// claim ai-hosts never sees the kind: an older receiver fails a delta
// with a kind it does not know (decodeChange), so the server strips the
// changes of hosts from its deltas, which keep their revisions.

// CapAIHosts: ai.host, and the records of hosts in the state.
const CapAIHosts = "ai-hosts"

// TypeAIHost is the message type of the registration.
const TypeAIHost = "ai.host"

// KindAIHost is the kind of a host's record in a delta; the change's id
// is the conversation's id.
const KindAIHost = "aihost"

func init() {
	register(func() Typed { return &AIHostReport{} })
}

// The bounds of ai.host.
const (
	// MaxAIHostTitle is the longest title, in bytes, the title of a pane.
	MaxAIHostTitle = 256
	// MaxAIHostHarness is the longest name of a harness, in bytes.
	MaxAIHostHarness = 32
	// MaxAIHosts is the most hosts a server keeps at a time; a further
	// conversation is refused with CodeLimit.
	MaxAIHosts = 256
	// MaxAIHostRecord is the longest record, in bytes, as encoding/json
	// writes it. The bounds of its fields alone do not bound the
	// encoding: <, > and & and every byte that is not UTF-8 take six bytes
	// each, so a cwd of 4 KiB could take 24 KiB, and MaxAIHosts of them
	// more than MaxMessage. With this bound the hosts of a snapshot take
	// at most MaxAIHosts times it, 2 MiB, and their changes in deltas
	// little more, which leaves half of MaxMessage to the rest of the
	// state. Every record of ordinary text within the bounds of its
	// fields fits: a cwd of 4 KiB with a title of 256 bytes takes about
	// 4.5 KiB.
	MaxAIHostRecord = 8 << 10
)

// AIHostReport is ai.host, a request: the host of the conversation ID
// says how it stands. The first one on a connection registers the
// conversation, each later one replaces the record; a connection
// registers one conversation only. ID is a version 4 UUID in lower case,
// which the server checks (internal/agent/resume); it travels as
// "conversation" because "id" is the request's id on the wire. Cwd is the
// absolute directory the conversation works in, Title what its view
// shows as its title, Harness the harness it runs on now (claude or
// codex), Status idle, working or blocked (a question waits), Since the
// unix ms of the last change of the status, and Pid the host's process,
// which the server logs and does not trust. The ok has no result.
type AIHostReport struct {
	ID      string `json:"conversation"`
	Title   string `json:"title"`
	Cwd     string `json:"cwd"`
	Harness string `json:"harness"`
	Status  string `json:"status"`
	Since   int64  `json:"since"`
	Pid     int    `json:"pid,omitempty"`
}

func (AIHostReport) Type() string { return TypeAIHost }

// Check reports what makes the request invalid before anything is looked
// up: no conversation, a cwd that is empty, relative, longer than
// MaxAIPath or holding a NUL, a title longer than MaxAIHostTitle, a
// harness longer than MaxAIHostHarness or holding a NUL, a status other
// than idle, working or blocked, a negative since or pid, or a record
// (Record) longer than MaxAIHostRecord once encoded. The
// conversation's form is the server's to check (internal/agent/resume);
// the title's control characters are the server's to strip.
func (q AIHostReport) Check() error {
	switch {
	case q.ID == "":
		return errors.New("conversation is missing")
	case q.Cwd == "":
		return errors.New("cwd is missing")
	case !filepath.IsAbs(q.Cwd):
		return errors.New("cwd must be an absolute path")
	case len(q.Cwd) > MaxAIPath:
		return errors.New("cwd is longer than 4 KiB")
	case strings.ContainsRune(q.Cwd, 0):
		return errors.New("cwd holds a NUL")
	case len(q.Title) > MaxAIHostTitle:
		return errors.New("title is longer than 256 bytes")
	case len(q.Harness) > MaxAIHostHarness:
		return errors.New("harness is longer than 32 bytes")
	case strings.ContainsRune(q.Harness, 0):
		return errors.New("harness holds a NUL")
	case q.Status != StatusIdle && q.Status != StatusWorking && q.Status != StatusBlocked:
		return errors.New("status must be idle, working or blocked")
	case q.Since < 0:
		return errors.New("since must not be negative")
	case q.Pid < 0:
		return errors.New("pid must not be negative")
	case q.Record().Encoded() > MaxAIHostRecord:
		return errors.New("the record is longer than 8 KiB as JSON")
	}
	return nil
}

// Record is the record of the request as the state carries it.
func (q AIHostReport) Record() AIHost {
	return AIHost{Conversation: q.ID, Title: q.Title, Cwd: q.Cwd, Harness: q.Harness, Status: q.Status, Since: q.Since}
}

// AIHost is the record of a conversation of devtools ai that runs outside
// devtools; Conversation is its key. It has no pane, tab or session.
type AIHost struct {
	Conversation string `json:"conversation"`
	Title        string `json:"title"`
	Cwd          string `json:"cwd"`
	Harness      string `json:"harness"` // AIHarnessClaude, AIHarnessCodex, else Unknown
	Status       string `json:"status"`  // StatusIdle, StatusWorking, StatusBlocked, else Unknown
	Since        int64  `json:"since"`   // unix ms of the last status change
}

// Encoded is the length of h as encoding/json writes it, in bytes, which
// MaxAIHostRecord bounds.
func (h AIHost) Encoded() int {
	b, err := json.Marshal(h)
	if err != nil {
		panic("proto: encode an ai host: " + err.Error()) // strings and ints only: never
	}
	return len(b)
}

func (h *AIHost) normalize() {
	switch h.Harness {
	case AIHarnessClaude, AIHarnessCodex:
	default:
		h.Harness = Unknown
	}
	switch h.Status {
	case StatusIdle, StatusWorking, StatusBlocked:
	default:
		h.Status = Unknown
	}
}
