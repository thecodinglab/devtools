package proto

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

// What the server gains for devtools on a phone (docs/mobile-plan.md,
// sections 4 to 7; docs/mobile-protocol.md, section 5, is the contract):
// ai.notice, ai.open, the passive view, and the files and the program
// through which the server has a push sent. None of it is the phone's
// alone: a phone speaks the protocol of a window, through devtools phone
// bridge, and the server is not told that it is one.
//
// Agent.Conversation needs no capability: a receiver that does not know the
// field ignores it, and one that misses it takes the conversation as not
// known.

// Capabilities of phone.go. A server announces one only when it does what
// the capability says.
const (
	// CapAINotices: ai.notice.
	CapAINotices = "ai-notices"
	// CapAIOpen: ai.open. A server whose Options.Shell is set does not
	// announce it: such a shell is started as configured and resumes
	// nothing (server/resume.go).
	CapAIOpen = "ai-open"
	// CapViewPassive: ViewSet.Passive and ViewSet.Clipboard. A server
	// without it ignores both fields and would take the request for one of
	// a window, so a client sends them only to a server that claims it.
	CapViewPassive = "view-passive"
)

// Message types of phone.go.
const (
	TypeAINotice = "ai.notice"
	TypeAIOpen   = "ai.open"
)

func init() {
	register(func() Typed { return &AIHostNotice{} })
	register(func() Typed { return &AIOpen{} })
}

// --- ai.notice (capability ai-notices) ---

// The events of an ai.notice. The field has no "unknown": any other value
// makes the request invalid.
const (
	NoticeQuestion = "question" // a request waits for the user, of any kind
	NoticeFailed   = "failed"   // a turn ended failed, or its harness ended before it did
	NoticeDone     = "done"     // a turn ended ok
)

// The bounds of ai.notice.
const (
	// MaxNoticeID is the longest id of a notice, in bytes. An id is of
	// ASCII letters, digits and '-' alone.
	MaxNoticeID = 128
	// MaxNoticeTurn is the longest ref of a turn, in bytes.
	MaxNoticeTurn = 256
	// MaxNoticesKept is how many ids of notices a server remembers, on
	// disk, so that neither a reconnect of a host nor a restart of the
	// server tells the same thing twice.
	MaxNoticesKept = 1024
)

// AIHostNotice is ai.notice, a request: the host of the conversation says
// that something happened that the user may have to be told of, once per
// question, failure and finished turn. (AINotice is another thing, a
// notice of ai.search.) A turn the user interrupted gives none.
//
// It comes on a one-shot connection of this machine that claims
// ai-notices, from a host in a pane as from one outside: the connection of
// ai.host where the host has one, else one of its own that sends no
// ai.host. As ai.host, it is refused on a remote connection.
//
// Notice names what happened and stays the same however often it is
// reported: "q-" and the token of the question, or "t-" and the first 32
// hex digits of the SHA-256 of the conversation's id, a NUL and the ref of
// the turn. After every connection that comes up the host reports the
// questions that are open and its last turn again, Again set; the server
// drops the ids it knows. A server that sees an id for the first time with
// Again set, and At older than ten minutes, remembers it and tells nobody.
//
// The ok is an AIHostNoticeResult.
type AIHostNotice struct {
	Conversation string `json:"conversation"`
	Event        string `json:"event"` // NoticeQuestion, NoticeFailed, NoticeDone
	Notice       string `json:"notice"`
	Turn         string `json:"turn,omitempty"` // the ref of the turn, of its newest message when it covers several; "" for a question outside any
	At           int64  `json:"at"`             // unix ms of when it happened
	Title        string `json:"title"`          // as in ai.host
	Cwd          string `json:"cwd"`            // as in ai.host
	Harness      string `json:"harness"`        // as in ai.host
	// Spawned is set for a conversation another one spawned: its done is
	// told to nobody, since its parent reads the result.
	Spawned bool `json:"spawned,omitempty"`
	Again   bool `json:"again,omitempty"`
}

// AIHostNoticeResult is the ok of ai.notice: Known says that the server
// had seen the id already and did nothing.
type AIHostNoticeResult struct {
	Known bool `json:"known"`
}

func (AIHostNotice) Type() string { return TypeAINotice }

// Check reports what makes the request invalid before anything is looked
// up. The form of the conversation's id is the server's to check
// (internal/agent/resume), as for ai.host.
func (n AIHostNotice) Check() error {
	switch n.Event {
	case NoticeQuestion, NoticeFailed, NoticeDone:
	default:
		return errors.New("event must be question, failed or done")
	}
	switch {
	case !noticeID(n.Notice):
		return errors.New("notice must be 1 to 128 letters, digits and -")
	case len(n.Turn) > MaxNoticeTurn:
		return errors.New("turn is longer than 256 bytes")
	case n.At <= 0:
		return errors.New("at must be a time")
	}
	// The members it shares with ai.host have the bounds of ai.host.
	return AIHostReport{ID: n.Conversation, Title: n.Title, Cwd: n.Cwd, Harness: n.Harness, Status: StatusIdle}.Check()
}

func noticeID(s string) bool {
	if s == "" || len(s) > MaxNoticeID {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// --- ai.open (capability ai-open) ---

// AIOpen is ai.open, a request of any connection: a pane that runs the
// conversation, without anybody displaying it. The server finds the pane
// that runs it or will (a pane reserved for the id by an earlier ai.open,
// a pane that sleeps with the conversation as what it resumes, a pane whose
// agent reports it), else it adds a tab to the session of Cwd, opening the
// session with the label Name when there is none, reserves the new pane
// for the id before it starts anything, and leaves the session's current
// tab as it is. Then it starts the pane, as after a restart, unless it
// runs. So a repeat finds the pane of the first. The first pane of a
// session opened for it is the conversation's, and a pane that only shows
// the conversation (a view of a host elsewhere) is not taken for it.
//
// Codes: CodeInvalid, CodeNoDir, CodeLimit, CodeUnsupported (a configured
// shell). An ok says that the pane runs, not that the conversation does:
// the pane's command falls back to a shell when devtools ai resume fails.
type AIOpen struct {
	Conversation string `json:"conversation"`
	Cwd          string `json:"cwd"`            // absolute
	Name         string `json:"name,omitempty"` // the label of a session opened for it
}

// AIOpenResult is the ok of ai.open. Started says that this request
// started the pane; false: it ran already.
type AIOpenResult struct {
	Pane    string `json:"pane"`
	Tab     string `json:"tab"`
	Session string `json:"session"`
	Started bool   `json:"started"`
}

func (AIOpen) Type() string { return TypeAIOpen }

// Check reports what makes the request invalid before anything is looked
// up: no conversation, or a cwd or a name out of its bounds.
func (q AIOpen) Check() error {
	switch {
	case q.Conversation == "":
		return errors.New("conversation is missing")
	case !filepath.IsAbs(q.Cwd):
		return errors.New("cwd must be an absolute path")
	case len(q.Cwd) > MaxAIPath || strings.ContainsRune(q.Cwd, 0):
		return errors.New("cwd is longer than 4 KiB or holds a NUL")
	case len(q.Name) > MaxAIHostTitle:
		return errors.New("name is longer than 256 bytes")
	}
	return nil
}

// --- What the server has pushed (docs/mobile-protocol.md, section 9) ---

// PhoneDirName is the directory of devtools phone inside StateDir.
const PhoneDirName = "phone"

// PushWantedName is the file in PhoneDirName that says what the paired
// devices want to be told, written by devtools phone (push.set, a pairing,
// a revocation) and read by the server, which knows no device: without the
// file, or with Notify false and no Activities, it runs no program.
const PushWantedName = "wanted.json"

// The bounds of PushWanted.
const (
	MaxPushWanted     = 256 << 10 // bytes of the file
	MaxPushFollow     = 256       // conversations one device follows on one machine
	MaxPushActivities = 8         // live activities of one device
)

// PushWanted is the file PushWantedName: the union of what every paired
// device asked for with push.set. It names no device and holds no token.
type PushWanted struct {
	Notify     bool     `json:"notify"`               // some device takes notifications
	Follow     []string `json:"follow,omitempty"`     // the conversations whose done is told, sorted
	Activities []string `json:"activities,omitempty"` // the conversations with a live activity, sorted
}

// PushJobEnv names the environment variable `devtools phone push` reads its
// job from, as the JSON of one PushJob, as AISearchEnv does for a search.
const PushJobEnv = "DEVTOOLS_PHONE_PUSH"

// PushAwakeMinutes is how long the server keeps the machine awake after a
// push of a notice, so that the user finds it when they answer.
const PushAwakeMinutes = 30

// The bounds of a push job.
const (
	MaxPushJob    = 16 << 10 // the JSON of a PushJob
	MaxPushResult = 4 << 10  // the JSON of a PushResult, and its line break
)

// The kinds of a PushJob.
const (
	// PushNotice: something happened that the user is told of.
	PushNotice = "notice"
	// PushActivity: the status of a conversation with a live activity
	// changed, or it still works and the activity would go stale.
	PushActivity = "activity"
)

// PushJob is what the server hands the program that sends: it runs its own
// image, `devtools phone push`, once per job, with the job in PushJobEnv
// and the state directory of devtools ai in EnvAIState. The program picks
// the devices, asks the conversation's host for the text (ai.turn), signs,
// encrypts and posts, and prints one PushResult as a line of JSON.
//
// Conversation is "" for a Claude or Codex started without devtools ai,
// which is known by its Pane; its notices have Kind claude or codex and an
// id the server makes, "p-" and the first 32 hex digits of the SHA-256 of
// its boot id, a NUL, the pane, a NUL and the time in unix ms.
type PushJob struct {
	Kind         string `json:"kind"`             // PushNotice, PushActivity
	Event        string `json:"event,omitempty"`  // of a notice: NoticeQuestion, NoticeFailed, NoticeDone
	Notice       string `json:"notice,omitempty"` // of a notice: its id
	Conversation string `json:"conversation,omitempty"`
	Turn         string `json:"turn,omitempty"`
	Pane         string `json:"pane,omitempty"`
	Agent        string `json:"agent"`  // AgentAI, AgentClaude, AgentCodex
	Status       string `json:"status"` // StatusIdle, StatusWorking, StatusBlocked, StatusDone at the time of the job
	Since        int64  `json:"since"`  // unix ms of the last change of Status
	Title        string `json:"title"`
	Cwd          string `json:"cwd"`
	At           int64  `json:"at"`    // unix ms of when it happened
	Waits        int    `json:"waits"` // how many agents of this machine wait for the user now
}

// Encoded is the job as PushJobEnv carries it, false when it is longer than
// MaxPushJob.
func (j PushJob) Encoded() (string, bool) {
	b, err := json.Marshal(j)
	if err != nil || len(b) > MaxPushJob {
		return "", false
	}
	return string(b), true
}

// The reasons of a PushResult that sent nothing and did not fail.
const (
	PushSkipAnswered = "answered"  // the question is no longer open, or another turn has begun
	PushSkipNoDevice = "no-device" // no device wants it
	PushSkipNoKey    = "no-key"    // the config names no key for Apple's service
)

// PushResult is what the program of a PushJob prints. Sent counts the
// devices Apple took it for. Error is the last failure, for the log; the
// program has kept it for push.status. After a result with Sent above 0
// for a PushNotice the server holds the machine awake for
// PushAwakeMinutes.
type PushResult struct {
	Sent    int    `json:"sent"`
	Skipped string `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
}
