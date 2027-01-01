// Package harness is the contract between devtools ai and the coding
// agents it drives, Claude Code and Codex (section 4 of docs/ai-plan.md):
// the Driver that speaks a harness's protocol over a Pipe, the Session it
// returns, and the normalized events every Session emits. It also holds
// what every driver shares: the bounded NDJSON line reader, the byte ring
// for stderr and unknown frames, the frame counter, the version check, the
// closing of items a turn left running, and Fake, a scriptable Session for
// the tests of the host and the TUI.
//
// The package starts no process and opens no file: a Spawner hands it a
// Pipe, and the drivers under it are codecs over that pipe. It imports the
// standard library and internal/session only (import rule 15), so the
// codecs can be tested against recorded transcripts with no binary on the
// machine.
//
// Concurrency, as section 2 of the plan has it for the host: a Session owns
// one goroutine that reads the harness's stdout and one that drains its
// stderr; every write to the harness goes through one writer, so the
// methods of a Session are safe for concurrent use and never interleave
// two frames; Events has exactly one consumer.
package harness

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// Name names a harness. It is the word the user types in /harness and the
// value of the harness field of a conversation's segments.
type Name string

// The harnesses devtools ai drives.
const (
	Claude Name = "claude"
	Codex  Name = "codex"
)

// Names lists every harness, in the order the pickers show them.
var Names = []Name{Claude, Codex}

// Valid reports whether n is one of Names.
func (n Name) Valid() bool {
	for _, k := range Names {
		if n == k {
			return true
		}
	}
	return false
}

// Spawner starts a harness process. internal/ai/proc starts the real
// binaries; aitest.Replay plays a recorded transcript in memory. argv[0] is
// the program, env the complete environment, dir the working directory.
// The process is killed when ctx ends before it exits.
type Spawner interface {
	Start(ctx context.Context, argv, env []string, dir string) (Pipe, error)
}

// Pipe is a running harness process. Read reads its stdout, Write writes
// its stdin.
//
//   - CloseWrite closes stdin only, so the harness sees EOF and ends by
//     itself; stdout stays readable until the harness closes it. It is the
//     first step of every shutdown (section 2: half-close, then drain).
//   - Close releases both ends at once and does not wait for the process.
//   - Stderr returns the reader of the harness's stderr. It is not part of
//     the plan's interface: it is added so that a driver can drain stderr on
//     a goroutine of its own into a Ring and show it as a debug notice, the
//     only place where, for example, Codex says that its exec policy refused
//     a command. Every call returns the same reader; it ends at EOF when the
//     process has closed its stderr.
//   - Pid is the process id, for the records and the keep-awake helper.
//   - Wait waits for the process to exit, after stdout and stderr have been
//     read to their end. It returns nil for exit code 0 and an *ExitError
//     otherwise. It may be called once.
//   - Kill ends the process at once. Wait then returns an *ExitError with
//     Signal set.
type Pipe interface {
	io.ReadWriteCloser
	CloseWrite() error
	Stderr() io.Reader
	Pid() int
	Wait() error
	Kill() error
}

// ExitError is how Wait reports an exit other than code 0. Code is -1 when
// a signal ended the process; Signal then names it ("killed").
type ExitError struct {
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
}

func (e *ExitError) Error() string {
	if e.Signal != "" {
		return "harness: ended by signal " + e.Signal
	}
	return fmt.Sprintf("harness: exit code %d", e.Code)
}

// Driver knows one harness's protocol.
type Driver interface {
	Name() Name
	// Probe starts the harness once and reports its version, whether the
	// user is logged in (codex account/read) and the models with their
	// efforts. A version below the driver's minimum is refused with a
	// *VersionError; one newer than tested sets Info.Provisional.
	Probe(ctx context.Context, sp Spawner) (Info, error)
	// Start starts a session as Options describe. The session ends when
	// the harness ends; Close ends it too.
	Start(ctx context.Context, sp Spawner, o Options) (Session, error)
}

// Options describes the session a Driver starts. StrictMCP is claude's
// alone; both drivers honour every other field.
//
// Fork, with Resume, continues in a new harness session forked from the
// one Resume names, which stays as it was (section 5: forking stays
// inside one harness): claude gets --fork-session after --resume, codex
// thread/fork in place of thread/resume. The session's id (SessionInfo.ID)
// is then the new session's, never Resume: claude's from the system/init
// of the first turn, so it is "" until then; codex's from the answer to
// thread/fork. A fork is a resume in all else, so Instructions and
// Preamble are dropped and CatchUp is honoured. Fork without Resume is an
// error of the caller's, ErrForkWithoutResume.
//
// What a resumed session takes differs from a new one (section 5, steps 3
// and 4): Instructions and Preamble go in as instructions, which claude
// freezes on the session's first request (a different appended text on
// --resume is silently ignored, P0) and which codex might duplicate when
// sent again on thread/resume (not tested in P0). So both drivers use them
// for a new session only and drop them when Resume is set; CatchUp is the
// only way to bring a resumed session up to date.
type Options struct {
	Cwd    string // the working directory of the harness
	Resume string // the harness session to resume: a claude session id or a codex thread id
	Fork   bool   // with Resume: continue in a new session forked from it, which takes a new id
	// Cut, with Fork, leaves a turn and everything after it out of the
	// fork (Cut): what a rewind or a fork at an earlier message of a
	// conversation starts from. nil forks the whole session.
	Cut    *Cut
	Model  string // "" is the harness's default
	Effort string // "" is the model's default

	// MCP lists the stdio servers injected into the session, today only
	// the devtools server: a --mcp-config file for claude, dotted
	// mcp_servers keys on thread/start and thread/resume for codex. Both
	// get them again on every resume, since neither keeps them (P0).
	MCP []MCPServer

	// StrictMCP keeps the user's own MCP servers out of a claude session
	// (--strict-mcp-config), for the conversations devtools spawns
	// (section 11). It is false for the conversations the user starts,
	// which keep the user's servers. Codex has no such switch; it ignores
	// the field.
	StrictMCP bool

	// Instructions are appended to the harness's own: claude
	// --append-system-prompt-file, codex developerInstructions. They are
	// used for a new session only.
	Instructions string

	// Preamble is the context carried over from another harness when this
	// session is new (section 5): the driver renders it with
	// RenderPreamble and appends it to Instructions. It is dropped when
	// Resume is set.
	Preamble []Item

	// CatchUp holds the turns since this harness last held the
	// conversation. The driver renders it with CatchUpText and puts the
	// block before the text of the first message it writes after the
	// start, never into the instructions. A Send that fails before its
	// message is written keeps the block for the next one.
	CatchUp []Item

	// From names the harness that held the turns of Preamble and CatchUp,
	// so the carried text can say whose they were. "" or an unknown name
	// says "another assistant".
	From Name

	// CarryMax bounds each of the rendered Preamble and CatchUp, in bytes
	// of text; 0 is DefaultCarryMax. The host sets it to a share of the
	// new model's context window (section 5).
	CarryMax int

	// ReadBack says where the turns that the rendered Preamble or CatchUp
	// leaves out can be read whole, so that its marker of them points
	// there (Carry.ReadBack); nil says nothing of it.
	ReadBack *ReadBack

	// Files writes the files a driver hands to its harness by path:
	// claude's instructions and its MCP config. It is needed by a claude
	// session with MCP servers, or new with Instructions or a Preamble;
	// Start fails without it then. The drivers open no files themselves
	// (import rule 15).
	Files Files
}

// ErrForkWithoutResume is the error of a Start whose Options set Fork and
// name no session to fork in Resume. It is refused before any process
// starts: a fork of nothing would otherwise silently start a new session.
var ErrForkWithoutResume = errors.New("harness: Options.Fork needs Options.Resume, the session to fork")

// ErrCutWithoutFork is the error of a Start whose Options set Cut and not
// Fork: a session is cut only in a fork of it, never in place, so that the
// session it was cut from goes on as it was.
var ErrCutWithoutFork = errors.New("harness: Options.Cut needs Options.Fork")

// Cut names the user message a fork is cut before (Options.Cut): the
// fork holds what the session held before that message, and neither the
// message nor anything after it. Item is the id of the message's user
// item as the driver reported it (claude: the uuid of the message; codex:
// the id of its userMessage item), Turn the id of the turn the message
// began (Item.Turn). Claude cuts at the message, codex at the turn: the
// caller names a message that began its turn.
type Cut struct {
	Item string `json:"item"`
	Turn string `json:"turn,omitempty"`
}

// ErrNoCut is the error of a Start whose fork cannot be cut before
// Options.Cut: the session does not hold that message or turn, or nothing
// comes before it in the session, so that a fork would hold nothing of
// it. The caller starts a session some other way (a new one with the
// earlier turns carried); no harness runs after it.
var ErrNoCut = errors.New("harness: the session cannot be cut before that message")

// CheckFork returns ErrForkWithoutResume when o sets Fork without Resume,
// and nil otherwise.
func (o Options) CheckFork() error {
	if o.Fork && o.Resume == "" {
		return ErrForkWithoutResume
	}
	if o.Cut != nil && !o.Fork {
		return ErrCutWithoutFork
	}
	return nil
}

// Files writes the files a driver passes to its harness by path, so that
// text that may be long or secret never goes onto argv (section 3,
// Injection; section 9). The host implements it: Write creates a new file
// of mode 0600, in a directory of mode 0700 that only devtools uses,
// holding exactly data, and returns its absolute path; the host removes
// every file it wrote for a session when that session ends. kind is one
// of the File kinds, for the file's name and the host's log; a session may
// write each kind once.
type Files interface {
	Write(kind string, data []byte) (path string, err error)
}

// The kinds of file a driver asks Files to write.
const (
	// FileInstructions holds claude's appended system prompt: the
	// Instructions and the rendered Preamble.
	FileInstructions = "instructions"
	// FileMCPConfig holds claude's --mcp-config, the credential among it.
	FileMCPConfig = "mcp-config"
)

// MCPServer is one stdio MCP server injected into a session. Env holds
// variables the server needs, the credential among them: claude gets them
// in the 0600 config file's env, codex through env_vars, which passes them
// by name from the app-server's environment, so the values never reach
// argv or the thread's config (section 9).
type MCPServer struct {
	Name        string
	Command     string
	Args        []string
	Env         map[string]string
	ToolTimeout time.Duration // 0 leaves the harness's default
}

// Session is one running harness session.
type Session interface {
	// Events is the stream of normalized events. It is closed when the
	// harness has ended and every event has been delivered.
	Events() <-chan Event
	// Send delivers a user message and returns the TurnRef of the turn it
	// starts or joins. A queued message is held by the driver until the
	// running turn ends; nothing queued reaches the harness before. An
	// error that is ErrMaybeSent leaves open whether the harness has the
	// message; after any other it never gets it.
	Send(ctx context.Context, in Input) (TurnRef, error)
	// Interrupt ends the running turn. cancelQueued also drops the
	// messages the driver holds (the second esc of section 8).
	Interrupt(ctx context.Context, cancelQueued bool) error
	// Withdraw takes back every message the driver holds and has not
	// written yet, in order, each with the ref Send returned and the
	// input as it was sent, images included; none of them runs. The
	// running turn goes on untouched. It takes them in the same step that
	// would otherwise start the first of them, so that a turn ending at
	// the same moment never starts one: a switch of harness (section 5)
	// hands them to the next session. A Send still in progress may hold a
	// message after Withdraw returns; the caller withdraws with none in
	// progress. A slash command the driver held as a message (Command, and
	// Compact where it is one) comes back marked as one (Held.Command). It
	// returns ErrClosed once the session has ended.
	//
	// Given refs, it takes back only the held messages of those refs, and
	// leaves the others held, in order: a view that pulls one queued
	// message back to edit it, or drops it, takes that one alone. A ref
	// that is not held (its turn has started, or it was never queued) is
	// left out of what it returns, which is then empty for it.
	Withdraw(refs ...TurnRef) ([]Held, error)
	// Answer answers the Request with this id, once: an id that is not
	// open (any more) is ErrNoRequest.
	Answer(ctx context.Context, requestID string, a Answer) error
	SetModel(ctx context.Context, model, effort string) error
	Compact(ctx context.Context) error
	// Command runs one of the harness's own slash commands.
	Command(ctx context.Context, name, args string) error
	// Complete lists the files an @ mention may complete prefix to, as
	// the harness ranks them, best first: paths relative to the session's
	// cwd with / as the separator, a directory ending in /. Paths outside
	// the cwd are left out. A harness that cannot complete returns
	// errors.ErrUnsupported; one that fails to returns its error.
	Complete(ctx context.Context, prefix string) ([]string, error)
	Info() SessionInfo
	// Close ends the session: it half-closes stdin, drains what the
	// harness still sends for a bounded time, then kills it.
	Close() error
}

// Reviewer is the optional interface of a Session whose harness reviews
// code on its own (section 7, preset review): codex's review/start. A
// caller finds it with a type assertion; a session without it (claude's,
// which has no counterpart) does not review, and a session that has it
// may still answer errors.ErrUnsupported when its harness's version does
// not know the request.
//
// Review starts the review as a turn of the session, on the same thread,
// and returns the TurnRef of that turn in the driver's own ref scheme, as
// Send does: the Turn events of the review carry it, so the host follows
// the review's turn, and takes its final agent message, as it follows a
// message's. The review's findings end the turn as its final agent item.
// A review is refused with ErrReviewBusy while a turn runs or starts,
// since it is not a message the driver could hold, and a session that has
// ended answers ErrClosed.
type Reviewer interface {
	Review(ctx context.Context, t ReviewTarget) (TurnRef, error)
}

// Killer is the optional interface of a Session whose driver can end its
// harness at once on purpose: the host's answer to an interrupt the
// harness does not obey (section 8 of the plan, Interrupt). Kill marks the
// end as the driver's own before it kills the harness's process group, so
// that the exit is no crash and gets no exited notice; the turn that ran
// ends as one the exit cut short (Turn.Exited), which the host, knowing it
// asked for the end, folds in as interrupted. The session then ends as it
// does after any exit, its events closed.
type Killer interface {
	Kill() error
}

// ErrReviewBusy is a Review refused because a turn of the session runs or
// starts; the review can be asked for again once that turn has ended.
var ErrReviewBusy = errors.New("harness: a review starts only when no turn runs")

// ReviewKind says what a review looks at.
type ReviewKind string

const (
	// ReviewBase reviews the changes of the current branch against the
	// base branch Branch.
	ReviewBase ReviewKind = "base"
	// ReviewUncommitted reviews the working tree: staged, unstaged and
	// untracked files.
	ReviewUncommitted ReviewKind = "uncommitted"
	// ReviewCustom reviews what Instructions ask for, in free form.
	ReviewCustom ReviewKind = "custom"
)

// ReviewTarget is what a Review looks at: Branch is set for ReviewBase
// only and Instructions for ReviewCustom only.
type ReviewTarget struct {
	Kind         ReviewKind
	Branch       string
	Instructions string
}

// Check reports a target that is not one of the three kinds with exactly
// the field its kind needs: a base review without a branch, a custom one
// without instructions, or a field its kind does not take.
func (t ReviewTarget) Check() error {
	switch t.Kind {
	case ReviewBase:
		if t.Branch == "" || t.Instructions != "" {
			return errors.New("harness: a base review needs a branch and takes no instructions")
		}
	case ReviewUncommitted:
		if t.Branch != "" || t.Instructions != "" {
			return errors.New("harness: a review of uncommitted changes takes no branch and no instructions")
		}
	case ReviewCustom:
		if t.Instructions == "" || t.Branch != "" {
			return errors.New("harness: a custom review needs instructions and takes no branch")
		}
	default:
		return fmt.Errorf("harness: unknown review kind %q", t.Kind)
	}
	return nil
}

// Delivery says when a message written while a turn runs reaches the
// harness. P0 (docs/ai-p0-results.md, section 1) settled the meaning of
// steer and now for Claude; Codex maps them onto turn/steer and
// turn/interrupt plus turn/start.
type Delivery string

const (
	// Queue holds the message until the running turn ends and then sends
	// it as the next turn. It is the zero value.
	Queue Delivery = ""
	// Steer writes the message while the turn runs, as a plain user
	// message: the harness takes it in after the next tool result, into
	// the same turn, or as the next turn when no tool call follows.
	Steer Delivery = "steer"
	// Now ends the running turn at its next safe point and runs the
	// message as a new turn: "interrupt and send".
	Now Delivery = "now"
)

// Valid reports whether d is one of the three deliveries.
func (d Delivery) Valid() bool { return d == Queue || d == Steer || d == Now }

// Held is a message a driver held when Withdraw took it back: the ref
// Send returned for it and the input as it was sent.
//
// Command is set on a slash command the driver held as a message, from
// Command or from a Compact the driver runs as /compact: the command's
// name without the slash, Args its arguments, and Input.Text the line the
// harness would have got. A command is its harness's own: it is given
// back only to a session of the same harness, with Command, never to
// another harness as a message, where it would be a prompt.
type Held struct {
	Ref     TurnRef
	Input   Input
	Command string
	Args    string
}

// Input is a user message.
type Input struct {
	Text     string
	Images   []Image
	Delivery Delivery
}

// Image is one image of a user message, as the host hands it to a driver,
// with the MediaType it sniffed. For the harness that takes images inline
// (claude), Data holds the bytes the host read and bounded, and Path is
// the file they came from; for the harness that reads images by path
// (codex localImage), Path is the host's own copy of those bytes and Data
// is nil. The drivers read no files.
type Image struct {
	Path      string
	MediaType string
	Data      []byte
}

// The bounds of the images of one message: at most MaxImages of them,
// each path at most MaxImagePath bytes and each file at most
// MaxImageBytes. The host refuses a message past them, the wire never
// carries more, and an Item's ImagePaths holds no more (BoundImagePaths).
// MaxImageBytes is above what the harnesses take themselves (a few MiB
// after their own scaling), so that they, not devtools, refuse a large
// photo in their own words, and it keeps the images of a message within
// 160 MiB of the host's memory while the message is on its way.
const (
	MaxImages     = 8
	MaxImagePath  = 4 << 10
	MaxImageBytes = 20 << 20
)

// BoundImagePaths returns the first MaxImages of paths that are not
// empty, each cut to MaxImagePath bytes at a UTF-8 boundary; nil when none
// is left. paths itself is not changed.
func BoundImagePaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		if len(out) == MaxImages {
			break
		}
		if p != "" {
			out = append(out, CutUTF8(p, MaxImagePath))
		}
	}
	return out
}

// ImagePaths returns the paths of images, bounded as BoundImagePaths
// bounds them.
func ImagePaths(images []Image) []string {
	paths := make([]string, len(images))
	for i, im := range images {
		paths[i] = im.Path
	}
	return BoundImagePaths(paths)
}

// TurnRef names the turn a Send started or joined: for claude the uuid the
// driver sets on the user message, for codex the turn's id.
type TurnRef string

// Info is what Probe reports.
type Info struct {
	Version  string
	LoggedIn bool
	Models   []Model
	// Provisional is set when the version is newer than the newest the
	// driver was tested with; it is shown as a notice, not refused.
	Provisional bool
}

// Model is one model a harness offers, with the reasoning efforts it
// accepts ("" when it takes none).
type Model struct {
	ID      string
	Efforts []string
}

// SessionInfo describes a running session. It is first filled from the
// harness's handshake (claude initialize, codex thread/start) and updated
// by later events; the Session event carries every update.
type SessionInfo struct {
	Harness  Name      `json:"harness"`
	ID       string    `json:"id,omitempty"` // claude session_id, codex thread id
	Version  string    `json:"version,omitempty"`
	Pid      int       `json:"pid,omitempty"`
	Cwd      string    `json:"cwd,omitempty"`
	Model    string    `json:"model,omitempty"`
	Effort   string    `json:"effort,omitempty"`
	Commands []Command `json:"commands,omitempty"`
}

// Command is one of the harness's slash commands, for the palette.
type Command struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Args        string `json:"args,omitempty"`
}

// The bounds of the slash commands a driver keeps of its harness's list
// (CutCommands). The list is foreign and goes into SessionInfo, which a
// Session event and every snapshot of the conversation carry whole; the
// bounds keep it far below a message of the wire, whatever the harness
// sends.
const (
	MaxCommands    = 500
	MaxCommandName = 64  // bytes of a command's name
	MaxCommandArgs = 64  // bytes of its argument hint
	MaxCommandDesc = 256 // bytes of its description
)

// MaxCommandsJSON bounds the JSON of a list CutCommands returns: each
// command is at most its three fields, every byte of which JSON may spell
// in six (\u0001), and the 40 bytes of the keys and punctuation.
const MaxCommandsJSON = 2 + MaxCommands*(40+6*(MaxCommandName+MaxCommandArgs+MaxCommandDesc))

// CutCommands returns the first MaxCommands of cs, each field cut to its
// bound at a UTF-8 boundary. cs itself is not changed.
func CutCommands(cs []Command) []Command {
	if len(cs) == 0 {
		return nil
	}
	out := make([]Command, 0, min(len(cs), MaxCommands))
	for _, c := range cs[:min(len(cs), MaxCommands)] {
		out = append(out, Command{
			Name:        CutUTF8(c.Name, MaxCommandName),
			Description: CutUTF8(c.Description, MaxCommandDesc),
			Args:        CutUTF8(c.Args, MaxCommandArgs),
		})
	}
	return out
}

// Answer answers a Request. A question takes Answers: for every question
// id, the chosen option labels or the free text; none declines it. An
// approval or an elicitation takes Decision, which must be one of the
// Request's Decisions as the harness spelled it; an accepted elicitation
// also takes Content, the JSON object its schema asks for.
//
// Message is the user's reason for a decline, one line: a question
// declined, or an approval denied. Claude Code gets it in the message of
// its deny, which the model reads; Codex's answers carry no text, and its
// driver leaves it out.
//
// Serial, when set, is the Request.Serial the answer is for: the driver
// refuses it with ErrNoRequest when the open request of the id is another.
type Answer struct {
	Answers  map[string][]string
	Decision string
	Content  json.RawMessage
	Message  string
	Serial   uint64
}

// IDs makes the ids a driver puts on the wire: claude request ids and user
// message uuids, codex client ids. Drivers take one in their constructor so
// that the event goldens of the codec tests are deterministic.
type IDs func() string

// RandomIDs returns random version 4 UUIDs, the ids of a real session.
func RandomIDs() IDs {
	return func() string {
		var b [16]byte
		rand.Read(b[:]) // never fails (crypto/rand)
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
}

// CountingIDs returns the UUIDs of the normalized recordings, in order from
// first: 00000000-0000-4000-8000-000000000001 and so on. It is safe for
// concurrent use.
func CountingIDs(first int) IDs {
	var mu sync.Mutex
	n := first
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
		n++
		return id
	}
}
