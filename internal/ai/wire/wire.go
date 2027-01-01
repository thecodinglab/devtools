// Package wire is the message family of a devtools ai host's unix
// endpoint (section 2 of docs/ai-plan.md, "Host endpoint"): the ai.*
// messages on the framing of internal/proto (a big-endian length and one
// JSON object of at most proto.MaxMessage bytes), how the events of a
// conversation are cut to fit that limit, and a Client that speaks it.
//
// A connection begins with ai.hello, as a view, or as a tool with the
// credential the host gave the devtools MCP process of its harness
// (section 3 of the plan, "Credential"). Then the client sends requests,
// each with an id, answered by "ok" or "err" with the same id:
//
//	ai.hello      -> ok Welcome      first, once
//	ai.state      -> ok StateReply   the snapshot, items cut to fit
//	ai.watch      -> ok              then ai.event messages without an id
//	ai.send       -> ok SendReply
//	ai.answer     -> ok
//	ai.interrupt  -> ok
//	ai.item       -> ok ItemReply    a whole item, in chunks
//	ai.switch     -> ok              once the new harness runs (Switch)
//	ai.tool       -> ok ToolReply    a tool call, on a tool's connection only
//	ai.turn       -> ok TurnReply    how the turn of a ref stands, never waiting
//	ai.cancel     -> ok              gives up the ai.send, ai.switch or control call of an id
//	ai.model      -> ok              sets the model and the effort of the next turns
//	ai.compact    -> ok              compacts the harness's context
//	ai.command    -> ok              runs one of the harness's slash commands
//	ai.complete   -> ok CompleteReply the files an @ mention may complete a prefix to
//	ai.notify     -> ok NotifyReply  a child's turn ended: a note for its idle parent
//	ai.agent      -> ok AgentReply   the transcript of a subagent, read from the harness
//	ai.rewind     -> ok              once the conversation goes on from before a message
//	ai.fork       -> ok ForkReply    a new conversation of this one, cut before a message
//	ai.title      -> ok              renames the conversation
//	ai.unqueue    -> ok UnqueueReply takes a queued message back from the harness
//	ai.stopagent  -> ok              stops one agent of the harness
//
// A view's connection takes every request but ai.tool; a tool's takes
// ai.tool only. A tool's hello is accepted only with the credential of the
// harness session the conversation runs on now: the credentials of earlier
// sessions, before a switch or a resume, are refused with an err of code
// credential, and so is every ai.tool of a connection whose session no
// longer runs the conversation, though its hello was accepted. The host runs every ai.tool on a goroutine of its own, so
// several calls of one connection run at once and a connection that
// closes cancels the calls it made: the MCP process dials one connection
// per call and closes it to cancel that call.
//
// Events carry item text cut to fit the wire; such an event is marked
// truncated, and the whole item is read by its id with ai.item, which
// returns the item's JSON in chunks well below the limit. A watcher that
// falls behind gets an ai.event of kind resync and sends ai.state again.
//
// ai.switch moves the conversation to another harness (section 5 of the
// plan, "Switching harness"). Its reply comes once the new harness runs,
// which may take as long as the running turn when the switch waits for
// it; a watcher sees an ai.event of kind segment at that point. The
// switches that cannot be made are answered with an err of code
// same-harness, no-harness or switching, and one that failed on the way
// with the code of its cause.
//
// ai.send and ai.switch may wait in the host: a message for the end of a
// switch, so that it reaches the new harness, and a switch for the end of
// the running turn. The host runs both off its reader, so that the answer
// or the interrupt such a wait needs gets through, the messages of one
// connection one at a time and in order, at most MaxQueuedSends waiting.
// ai.cancel gives up the one whose request id it names, as the end of a
// context does in process; it is answered ok whether or not that request
// still runs, and the request is answered too (an err, unless it was done
// already). The Client sends it when the context of a Send or a Switch
// ends before the reply, without waiting for its reply.
//
// ai.model, ai.compact, ai.command and ai.complete are the control calls:
// each passes through to the harness session that runs the conversation
// (conv.Conversation's methods of the same names). The host serves them
// as it serves ai.send, off its reader, in the same line as the messages
// of the connection, one at a time and in the order they came, so that a
// control call sent after a message reaches the harness after it; during
// a switch they wait for its end and reach the new harness, and ai.cancel
// gives up one that waits, as the Client sends it when the context of the
// call ends. A harness that does not offer one (errors.ErrUnsupported of
// its driver) is answered with an err of code not-offered, which Remote
// returns as an error that is errors.ErrUnsupported. The paths of a
// CompleteReply are cut in the host (conv.CutCompletions,
// CompleteReplyMsg).
//
// ai.agent reads the transcript of the agent of a subagent item
// (conv.AgentReader): the view names the item, and an agent below it (a
// workflow's agent, a nested one) by its id, never a file; the host looks
// the item up in its own state and asks the harness session that runs the
// conversation, which reads its own storage, and reads an agent below
// the item's only when that storage tells it is. The transcript goes to the view and nowhere else: not
// into the state, the events or the item log. The host runs it off its
// reader, at most MaxAgentReads of a connection at once, and ai.cancel
// gives it up, as the Client sends it when the context of the call ends.
// A harness that keeps no transcripts is answered with an err of code
// not-offered, an item that has no transcript with no-transcript, which
// Remote returns as errors.ErrUnsupported and harness.ErrNoTranscript; a
// host older than ai.agent answers unsupported. The reply is cut to fit
// (AgentReplyMsg).
//
// ai.rewind takes the conversation back to before a user message
// (conv.Conversation.Rewind), and ai.fork makes a new conversation of its
// turns before one (conv.Conversation.Fork), whose id the reply names.
// The host runs both off its reader, in the line of the connection's
// messages and control calls (a message sent after a rewind reaches the
// conversation after it), since a rewind may wait for the interrupt of
// the running turn; ai.cancel gives up one that still waits. A rewind's watchers see an ai.event of kind rewind,
// then one of kind segment. A turn that runs makes either an err of code
// busy (a rewind not asked to interrupt it), an item that is no user
// message one of code not-prompt, and a rewind during a switch one of
// code switching; a host older than them answers unsupported.
//
// ai.title renames the conversation (conv.Conversation.SetTitle): the
// host answers it on its reader, at once, as it answers ai.interrupt,
// since it reaches no harness and waits for nothing; its watchers see an
// ai.event of kind title. A title that holds nothing is an err of code
// no-title, which Remote returns as conv.ErrNoTitle; a host older than
// ai.title answers unsupported, which Remote returns as
// errors.ErrUnsupported.
//
// ai.unqueue takes one queued message back from the harness before its
// turn starts (conv.Unqueuer), as a switch takes the queue: the reply
// holds its text and the paths of its images (UnqueueReplyMsg). The host
// runs it off its reader, in the line of the connection's messages and
// control calls, so that it comes after the ai.send that queued the
// message. A ref that is not queued is an err of code not-queued, which
// Remote returns as conv.ErrNotQueued, and a switch that runs one of
// code switching.
//
// ai.stopagent asks the harness to stop the agent of one running
// subagent item (conv.AgentStopper), off the reader too. An item that is
// no running agent is an err of code no-agent, which Remote returns as
// harness.ErrNoAgent, and a harness that cannot stop one agent one of
// code not-offered. A host older than either answers unsupported, which
// Remote returns as errors.ErrUnsupported.
//
// ai.turn answers for the turn of a ref that ai.send returned (section 7
// of the plan, "Turn semantics"): working, needs_you, idle with how it
// ended and its final message, or ended when the harness ended first. A
// ref steered into a running turn answers for that turn, and an empty
// ref for the conversation's latest. A ref the host does not know, or no
// longer keeps, is an err of code no-turn. A host older than ai.turn
// answers it with an err of code unsupported, which Client.Turn returns
// as ErrTurnUnsupported.
//
// ai.notify comes from the host of a conversation spawned with notify,
// on a view's connection to its parent's endpoint, once one of its turns
// has ended (section 2 of the plan, "Results back to the parent"). It
// names the child and the turn, never any text: the parent reads the
// child's record, and refuses a child whose record does not name it as
// the parent to notify (NotifyNotChild) and a turn that is not the one the
// record keeps as its last (NotifyNoTurn). It queues a note it composes
// itself from that record only while it is idle, and answers queued false
// with the reason NotifyBusy otherwise: a parent that is busy learns of
// the turn through conversation_wait or conversation_status. A turn it
// queued a note of already is not noted again (NotifyNoted), so a request
// sent twice starts no second turn of the parent. The child sends it too
// when it starts to wait on the user for a request (Notify.Asking), which
// the parent checks against the request its record says it waits for
// (NotifyNoRequest) and notes once in the same way. A host older
// than ai.notify answers it with an err of code unsupported.
//
// What a host does beyond these, with a member that an older one ignores
// and answers ok to, it names in the welcome (Welcome.Features): the bounds
// of ai.state, the sender's own id of an ai.send and the token of a
// question. docs/mobile-protocol.md, section 6, is their contract.
//
// No message has a member "id" of its own: the envelope's "id" is the
// request's.
//
// Remote (remote.go) is the conv.Conversation a view talks to over this
// family: the remote implementation the conv package names, with which
// `devtools ai resume <id>` shows the conversation of a host that runs
// already.
//
// The package imports the standard library, internal/proto,
// internal/ai/harness and internal/ai/conv.
package wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// Version is the version of the ai.* family a Hello names. A host refuses
// another.
const Version = 1

// The message types.
const (
	TypeHello     = "ai.hello"
	TypeState     = "ai.state"
	TypeWatch     = "ai.watch"
	TypeEvent     = "ai.event"
	TypeSend      = "ai.send"
	TypeAnswer    = "ai.answer"
	TypeInterrupt = "ai.interrupt"
	TypeItem      = "ai.item"
	TypeSwitch    = "ai.switch"
	TypeTool      = "ai.tool"
	TypeTurn      = "ai.turn"
	TypeCancel    = "ai.cancel"
	TypeModel     = "ai.model"
	TypeCompact   = "ai.compact"
	TypeCommand   = "ai.command"
	TypeComplete  = "ai.complete"
	TypeNotify    = "ai.notify"
	TypeAgent     = "ai.agent"
	TypeRewind    = "ai.rewind"
	TypeFork      = "ai.fork"
	TypeTitle     = "ai.title"
	TypeUnqueue   = "ai.unqueue"
	TypeStopAgent = "ai.stopagent"
)

// Error codes of the family besides those of internal/proto
// (proto.CodeUnsupported, proto.CodeInvalid, proto.CodeInternal).
const (
	CodeEnded  = "ended"   // the conversation has ended, or its host is stopping
	CodeNoItem = "no-item" // ai.item for an id the host does not hold
	CodeHello  = "hello"   // a request before ai.hello, or a second ai.hello
	// CodeChanged answers ai.item for a later chunk of a snapshot the host
	// no longer holds, of an item that has changed since.
	CodeChanged = "changed"
	// The switches that cannot be made (conv.ErrSameHarness,
	// conv.ErrNoHarness, conv.ErrSwitching).
	CodeSameHarness = "same-harness"
	CodeNoHarness   = "no-harness"
	CodeSwitching   = "switching"
	// CodeCredential answers a tool's hello whose credential is not the
	// one of the harness session that runs now, and an ai.tool on a
	// connection whose session no longer runs the conversation.
	CodeCredential = "credential"
	// CodeNoTurn answers ai.turn for a ref the host does not know, or no
	// longer keeps, and for the latest turn of a conversation that has
	// had none.
	CodeNoTurn = "no-turn"
	// CodeNotOffered answers a control call (ai.model, ai.compact,
	// ai.command, ai.complete) that the harness the conversation runs on
	// does not offer: its driver returned errors.ErrUnsupported. It is not
	// proto.CodeUnsupported, which says that the host does not know the
	// request at all; Remote returns both as errors.ErrUnsupported.
	CodeNotOffered = "not-offered"
	// CodeNoTranscript answers ai.agent for an item that is no subagent of
	// the conversation, whose agent the harness has not named yet, or whose
	// transcript the harness does not find (harness.ErrNoTranscript).
	CodeNoTranscript = "no-transcript"
	// CodeBusy answers ai.rewind and ai.fork while a turn runs or a
	// message is queued (conv.ErrBusy), CodeNotPrompt an item that is no
	// user message of the conversation (conv.ErrNotPrompt).
	CodeBusy      = "busy"
	CodeNotPrompt = "not-prompt"
	// CodeNoTitle answers ai.title for a title that holds nothing but
	// blanks and control characters (conv.ErrNoTitle).
	CodeNoTitle = "no-title"
	// CodeNotInstalled and CodeTooOld answer an ai.switch (or ai.rewind)
	// whose harness did not start because it is not installed
	// (harness.ErrNotInstalled) or older than devtools ai supports
	// (harness.ErrTooOld); Remote returns errors that are those, so that
	// a remote view words them as a local one does. A host older than
	// them answers proto.CodeInternal with the error's text.
	CodeNotInstalled = "not-installed"
	CodeTooOld       = "too-old"
	// CodeNotQueued answers ai.unqueue for a ref that is not queued
	// (conv.ErrNotQueued), CodeNoAgent ai.stopagent for an item that is no
	// running agent of the harness that runs now (harness.ErrNoAgent).
	CodeNotQueued = "not-queued"
	CodeNoAgent   = "no-agent"
	// CodeSuperseded answers ai.answer with a Token that is not the one of
	// an open request: it was answered, withdrawn or replaced by a later
	// one, whatever its id (FeatureRequestToken).
	CodeSuperseded = "superseded"
	// CodeUncertain answers ai.send for a Client whose message was being
	// handed to the harness when the host before this one ended, or the
	// harness did: it may have reached it or not. Nothing is sent. It also
	// answers an ai.cancel that came after the harness had the message,
	// which a repeat then tells the outcome of. CodeClientTooOld answers one that
	// is older than the ids the conversation still keeps, so that the host
	// cannot tell whether it was sent; nothing is sent either
	// (FeatureClientID).
	CodeUncertain    = "uncertain"
	CodeClientTooOld = "client-too-old"
	// CodeNoImage answers ai.send with an image whose file is not there
	// (conv.ErrNoImage): it was not sent. A repeat of a message the host has
	// is answered by its id, whether the files are still there or not.
	CodeNoImage = "no-image"
)

// The features a host names in Welcome.Features: what it does with members
// that a host without the feature would ignore without a word. A client
// uses the member only when the feature is named. A host names one only
// once it does all that the feature says.
const (
	// FeatureStateLimit: State.Limit and State.Bytes.
	FeatureStateLimit = "state-limit"
	// FeatureClientID: Send.Client, with CodeUncertain and
	// CodeClientTooOld.
	FeatureClientID = "client-id"
	// FeatureRequestToken: harness.Request.Token in the state and the
	// events, Pending.Request and Pending.Token, and Answer.Token with
	// CodeSuperseded.
	FeatureRequestToken = "request-token"
)

// The variables the host gives the devtools MCP process of each harness
// session (section 3, "Credential"), as the env of the server it injects:
// claude puts them into the server's environment from its --mcp-config
// file, codex passes them by name (env_vars) from the app-server's own
// environment, which it otherwise clears to an allowlist (P0), so every
// one of them is named there.
const (
	// EnvCred holds the credential: 32 bytes of crypto/rand, base64 (URL
	// alphabet, no padding), new on every start of a harness session.
	EnvCred = "DEVTOOLS_AI_CRED"
	// EnvEndpoint holds the path of the host's endpoint, "" when the
	// conversation has none (a socket path too long for the system).
	EnvEndpoint = "DEVTOOLS_AI_ENDPOINT"
	// EnvConversation holds the conversation's id.
	EnvConversation = "DEVTOOLS_AI_CONVERSATION"
)

// Roles of a Hello.
const (
	RoleView = "view" // a TUI, or a tool reading the conversation
	RoleTool = "tool" // the devtools MCP process of the harness, with a credential
)

// Hello opens a connection. A view sends Role view and no credential; the
// devtools MCP process sends Role tool and the credential the host gave it
// in its environment (EnvCred).
type Hello struct {
	Version    int    `json:"version"`
	Role       string `json:"role"`
	Credential string `json:"credential,omitempty"`
}

func (Hello) Type() string { return TypeHello }

// Welcome is the ok reply to Hello. SpawnTurn is the ref of the first
// message of a conversation another one spawned, its spawn spec's prompt
// (store.Record.SpawnTurn), "" for any other conversation: the spawning
// side reads it from the hello it waits for (internal/ai/spawn) and binds
// conversation_status and conversation_wait to that turn. The host sends
// the prompt before it answers the first hello, so a spawned
// conversation's welcome always has it.
type Welcome struct {
	Version      int             `json:"version"`
	Conversation string          `json:"conversation"`
	Gen          uint64          `json:"gen"`
	Harness      harness.Name    `json:"harness"`
	SpawnTurn    harness.TurnRef `json:"spawn_turn,omitempty"`
	// Images says that the host reads the images of an ai.send
	// (Send.Images). A host of a build before them speaks the same Version
	// and decodes a Send without the field it does not know: it would send
	// the text alone and answer ok. So a view sends images only to a host
	// that says it reads them (Remote.Send, ErrImagesUnsupported).
	Images bool `json:"images,omitempty"`
	// Features names what else the host does that an older one would
	// ignore: the Feature constants. Images stays a member of its own.
	Features []string `json:"features,omitempty"`
}

// State asks for the snapshot. Limit, when positive, asks for at most so
// many of the newest items, and Bytes, when positive, for a reply whose
// items take at most about so many bytes of JSON (at least MinStateBytes;
// a smaller one counts as that): both hold, and what they leave out is
// counted in State.Omitted as what does not fit is, with State.History as it
// is then; the at_item of a segment counts from the start of the
// conversation all the same. The open requests are sent
// whole whatever Bytes says, and the queue is cut as without it. 0 asks for
// what a State without the member asks for. A host that does not name
// FeatureStateLimit ignores both and sends the whole snapshot.
type State struct {
	Limit int `json:"limit,omitempty"`
	Bytes int `json:"bytes,omitempty"`
}

// MinStateBytes is the least a State's Bytes asks for: one item cut to
// StateItemMax always fits.
const MinStateBytes = 128 << 10

func (State) Type() string { return TypeState }

// StateReply is the ok reply to State. Cut lists the items whose text was
// cut to fit; read them whole with Item. State.Omitted counts, beyond the
// host's own bound, the oldest items left out to fit. QueueCut says that
// the texts of the queued messages were cut, or the last of them left out
// (fitQueue).
type StateReply struct {
	State    conv.State `json:"state"`
	Cut      []string   `json:"cut,omitempty"`
	QueueCut bool       `json:"queue_cut,omitempty"`
}

// Watch subscribes the connection to the events from now on.
type Watch struct{}

func (Watch) Type() string { return TypeWatch }

// Event is one event of the conversation, sent without an id after Watch.
type Event struct {
	Event conv.Event `json:"event"`
}

func (Event) Type() string { return TypeEvent }

// Send is a user message (conv.Conversation.Send). Its images go as their
// paths only, never their bytes: the view and the host run on one machine
// (the endpoint is a unix socket), and the host reads each file itself,
// bounded, before it hands the message to the harness. A Send holds at
// most harness.MaxImages paths of at most harness.MaxImagePath bytes each;
// the host refuses one with more with an err of code invalid.
type Send struct {
	Text     string           `json:"text"`
	Images   []string         `json:"images,omitempty"`
	Delivery harness.Delivery `json:"delivery,omitempty"`
	// Client, when set, is the sender's own id of the message, so that a
	// repeat never sends it twice (FeatureClientID): a version 7 UUID in
	// lower case, whose time is when the sender made it (ClientTime), or
	// the id of the conversation itself, for the first message of a
	// prepared one. The host admits an id once. A repeat while the first is
	// on its way waits for it, and one after it gets the same ref. The
	// host keeps the newest MaxClients ids of a conversation in its record,
	// each written as pending before the message goes to the harness and
	// with its ref after; when the first of these writes fails, the message
	// is refused (proto.CodeInternal) and was not sent. A pending id found
	// at the start of a host is CodeUncertain from then on, and an id that
	// is not kept and not newer than the newest one ever dropped is
	// CodeClientTooOld. Text, Images and Delivery of an id the host knows are
	// not looked at; a sender still gives them all again, since the message
	// before may never have come.
	Client string `json:"client,omitempty"`
}

// MaxClients is how many of the newest ids of ai.send a conversation
// keeps.
const MaxClients = 64

// ClientTime returns the time in the id of a Send.Client, to the
// millisecond, and whether the id is a version 7 UUID in lower case.
func ClientTime(id string) (time.Time, bool) {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' || strings.ToLower(id) != id {
		return time.Time{}, false
	}
	b, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(b) != 16 || b[6]>>4 != 7 || b[8]>>6 != 2 {
		return time.Time{}, false
	}
	ms := int64(b[0])<<40 | int64(b[1])<<32 | int64(b[2])<<24 | int64(b[3])<<16 | int64(b[4])<<8 | int64(b[5])
	return time.UnixMilli(ms), true
}

// ErrImagePaths is the error of a message whose images cannot go over the
// wire: an image without a path, more than harness.MaxImages images, or a
// path longer than harness.MaxImagePath.
var ErrImagePaths = fmt.Errorf("wire: a message takes at most %d images, each by a path of at most %d bytes", harness.MaxImages, harness.MaxImagePath)

// ErrImagesUnsupported is the error of a message with images to a host
// whose welcome does not say that it reads them (Welcome.Images): a host
// of an older build, which would drop them.
var ErrImagesUnsupported = errors.New("wire: the conversation's host is older than images and would send the text alone; send it again once the host has been restarted")

// ImagePaths returns the paths of images as a Send carries them, or
// ErrImagePaths when they do not fit it.
func ImagePaths(images []harness.Image) ([]string, error) {
	if len(images) > harness.MaxImages {
		return nil, ErrImagePaths
	}
	var paths []string
	for _, im := range images {
		if im.Path == "" || len(im.Path) > harness.MaxImagePath {
			return nil, ErrImagePaths
		}
		paths = append(paths, im.Path)
	}
	return paths, nil
}

// Input returns the message of a Send as the host hands it on: its images
// by path, their bytes still to be read. It returns ErrImagePaths when the
// paths do not fit the bounds of a Send.
func (s Send) Input() (harness.Input, error) {
	in := harness.Input{Text: s.Text, Delivery: s.Delivery}
	if len(s.Images) > harness.MaxImages {
		return harness.Input{}, ErrImagePaths
	}
	for _, p := range s.Images {
		if p == "" || len(p) > harness.MaxImagePath {
			return harness.Input{}, ErrImagePaths
		}
		in.Images = append(in.Images, harness.Image{Path: p})
	}
	return in, nil
}

func (Send) Type() string { return TypeSend }

// SendReply is the ok reply to Send.
type SendReply struct {
	Ref harness.TurnRef `json:"ref"`
}

// Answer answers a request of the harness. Message is the reason given
// with a decline (harness.Answer.Message); a host of a build before it
// decodes the Answer without it and declines without the reason.
type Answer struct {
	Request  string              `json:"request"`
	Answers  map[string][]string `json:"answers,omitempty"`
	Decision string              `json:"decision,omitempty"`
	Content  json.RawMessage     `json:"content,omitempty"`
	Message  string              `json:"message,omitempty"`
	// Token, when set, is the harness.Request.Token of the request the
	// answer was made for (FeatureRequestToken): the host answers the open
	// request of that token, whatever Request says, and refuses the answer
	// with CodeSuperseded when none is open. Without it the answer goes to
	// the open request of the id Request.
	Token string `json:"token,omitempty"`
}

func (Answer) Type() string { return TypeAnswer }

// Interrupt ends the running turn; CancelQueued also drops the queue.
type Interrupt struct {
	CancelQueued bool `json:"cancel_queued,omitempty"`
}

func (Interrupt) Type() string { return TypeInterrupt }

// Item asks for the JSON of a whole item from Offset on. The item's id
// goes in "item": "id" is the envelope's, the request's own id.
//
// An item can change between two chunks (a command that ends while its
// output is read), and chunks of two snapshots do not make an item. So
// the first chunk, at offset 0, takes the item as it is and its reply
// carries Sum; every later chunk names that Sum, and the host answers it
// from the same snapshot or, when it no longer holds that snapshot and the
// item has changed, with an err of code changed, after which the reader
// starts again from offset 0.
type Item struct {
	ID     string `json:"item"`
	Offset int64  `json:"offset,omitempty"`
	Sum    string `json:"sum,omitempty"`
}

func (Item) Type() string { return TypeItem }

// ItemReply is the ok reply to Item: Data holds the bytes of the item's
// JSON from Offset on, at most ItemChunk of them (base64 on the wire);
// Total is the length of the whole JSON and Sum its SHA-256, in hex.
type ItemReply struct {
	ID     string `json:"item"`
	Offset int64  `json:"offset"`
	Total  int64  `json:"total"`
	Sum    string `json:"sum"`
	Data   []byte `json:"data"`
}

// ItemChunk bounds the data of one ItemReply: two MiB, which base64 makes
// 2.7 MiB, below proto.MaxMessage.
const ItemChunk = 2 << 20

// Switch moves the conversation to another harness
// (conv.Conversation.Switch); Interrupt ends a running turn first instead
// of waiting for its end. WaitMS, when positive, bounds in milliseconds
// how long the host waits for the running turn before it gives the switch
// up, as the context of a Switch in process does; the end of the
// connection gives it up too. The host answers it once the new harness
// runs, and goes on reading the connection meanwhile, so that an answer
// or an interrupt the running turn waits for reaches it.
type Switch struct {
	Harness   harness.Name `json:"harness"`
	Model     string       `json:"model,omitempty"`
	Interrupt bool         `json:"interrupt,omitempty"`
	WaitMS    int64        `json:"wait_ms,omitempty"`
}

func (Switch) Type() string { return TypeSwitch }

// Rewind takes the conversation back to before the user message of the
// item Item (conv.Conversation.Rewind); Interrupt ends a running turn, and
// drops the queue, rather than be refused. The host answers it once the
// conversation goes on in its new segment.
type Rewind struct {
	Item      string `json:"item"`
	Interrupt bool   `json:"interrupt,omitempty"`
}

func (Rewind) Type() string { return TypeRewind }

// Fork makes a new conversation of this one, cut before the user message
// of the item Item, or whole when Item is "" (conv.Conversation.Fork).
type Fork struct {
	Item string `json:"item,omitempty"`
}

func (Fork) Type() string { return TypeFork }

// Title renames the conversation (conv.Conversation.SetTitle).
type Title struct {
	Title string `json:"title"`
}

func (Title) Type() string { return TypeTitle }

// Unqueue takes the queued message of Ref back from the harness
// (conv.Unqueuer).
type Unqueue struct {
	Ref harness.TurnRef `json:"ref"`
}

func (Unqueue) Type() string { return TypeUnqueue }

// UnqueueReply is the ok reply to Unqueue: the message taken back, its
// text and the paths of its images, cut to fit (UnqueueReplyMsg).
type UnqueueReply struct {
	Text   string   `json:"text"`
	Images []string `json:"images,omitempty"`
}

// UnqueueTextMax bounds the text of an UnqueueReply, in bytes: JSON spells
// a byte in at most six, so a text of this length and the paths of
// harness.MaxImages images still fit one message. A message queued over
// the wire came in one message already, so only a longer one a local view
// queued is cut.
const UnqueueTextMax = (proto.MaxMessage - 64<<10) / 6

// UnqueueReplyMsg returns the reply to Unqueue for the message in: its
// text cut to UnqueueTextMax at a UTF-8 boundary, and its images by their
// paths, those too long for the wire left out.
func UnqueueReplyMsg(id uint64, in harness.Input) proto.Msg {
	r := UnqueueReply{Text: conv.CutText(in.Text, UnqueueTextMax)}
	for _, im := range in.Images {
		if im.Path != "" && len(im.Path) <= harness.MaxImagePath && len(r.Images) < harness.MaxImages {
			r.Images = append(r.Images, im.Path)
		}
	}
	return proto.OKReply(id, r)
}

// StopAgent stops the agent of the running subagent item Item
// (conv.AgentStopper).
type StopAgent struct {
	Item string `json:"item"`
}

func (StopAgent) Type() string { return TypeStopAgent }

// ForkReply names the conversation a Fork made.
type ForkReply struct {
	Conversation string `json:"conversation"`
}

// Cancel gives up the request of the connection whose id is Request, an
// ai.send or an ai.switch that still waits in the host. The request's own
// id goes in "request": "id" is the envelope's.
type Cancel struct {
	Request uint64 `json:"request"`
}

func (Cancel) Type() string { return TypeCancel }

// MaxQueuedSends bounds the ai.send requests and control calls of one
// connection that the host holds at once, the one it runs included; one
// more is refused with the code internal. A view waits for the reply of
// each, so it never has more than a few.
const MaxQueuedSends = 64

// Model sets the model and the effort of the next turns
// (conv.Conversation.SetModel); "" keeps either as it is.
type Model struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

func (Model) Type() string { return TypeModel }

// Compact asks the harness to compact its context.
type Compact struct{}

func (Compact) Type() string { return TypeCompact }

// Command runs one of the harness's own slash commands: Name without the
// slash, and its arguments.
type Command struct {
	Name string `json:"name"`
	Args string `json:"args,omitempty"`
}

func (Command) Type() string { return TypeCommand }

// Complete asks for the files an @ mention may complete Prefix to.
type Complete struct {
	Prefix string `json:"prefix"`
}

func (Complete) Type() string { return TypeComplete }

// CompleteReply is the ok reply to Complete: at most conv.MaxCompletions
// paths, each at most conv.MaxCompletionPath bytes and without control
// characters, as the host cut them (CompleteReplyMsg).
type CompleteReply struct {
	Paths []string `json:"paths"`
}

// CompleteReplyMsg returns the reply to Complete for paths: cut by
// conv.CutCompletions, then, should the JSON still take more than
// proto.MaxMessage (only paths of nothing but characters that JSON spells
// in six bytes could), the last half of the paths dropped until it fits.
func CompleteReplyMsg(id uint64, paths []string) proto.Msg {
	paths = conv.CutCompletions(paths)
	for {
		m := proto.OKReply(id, CompleteReply{Paths: paths})
		if len(m.Body) <= proto.MaxMessage || len(paths) == 0 {
			return m
		}
		paths = paths[:len(paths)/2]
	}
}

// Agent asks for the transcript of the agent of a subagent item
// (conv.AgentReader.Agent). The item's id goes in "item": "id" is the
// envelope's. Sub names an agent below the item's (conv.AgentReader), ""
// the item's own.
type Agent struct {
	Item string `json:"item"`
	Sub  string `json:"sub,omitempty"`
}

func (Agent) Type() string { return TypeAgent }

// AgentReply is the ok reply to Agent: the transcript as the host read it
// from its harness, cut to fit (AgentReplyMsg).
type AgentReply struct {
	Doc harness.AgentDoc `json:"doc"`
}

// MaxAgentReads bounds the ai.agent requests of one connection that the
// host runs at once; one more is refused with the code internal. A view
// reads one transcript at a time, again every second or so while its
// agent runs.
const MaxAgentReads = 4

// AgentItemMax bounds every item of an AgentReply before the oldest are
// dropped. An agent's items cannot be read whole with ai.item, which reads
// the conversation's own: the view of a transcript draws what it got, and
// a tool's output is drawn folded, its first lines.
const AgentItemMax = 32 << 10

// AgentReplyMsg returns the reply to Agent for doc: bounded by
// conv.CutAgent, every item cut to AgentItemMax (fitAgentItem), then the
// oldest items dropped, and counted in Omitted, until the reply fits
// proto.MaxMessage with id. An item that cannot be cut to AgentItemMax (an
// id of more than that) is left out where it was, and counted in Omitted
// too, so that the items around it still come. A reply that still does
// not fit with no item left (a workflow of a thousand agents whose every
// string is all control characters, which JSON spells in six bytes each)
// has the strings of its agents, but their ids, cut shorter and shorter,
// and then loses its last agents half by half, as fitQueue does. The
// sizes of the items are taken once: the items to drop are counted from
// them, so that a doc of many large items is encoded about once, not once
// per drop.
func AgentReplyMsg(id uint64, doc harness.AgentDoc) proto.Msg {
	doc = conv.CutAgent(doc)
	items := make([]harness.Item, 0, len(doc.Items))
	sizes := make([]int, 0, len(doc.Items))
	total := 0
	for _, it := range doc.Items {
		it, n, ok := fitAgentItem(it)
		if !ok {
			doc.Omitted++
			continue
		}
		items = append(items, it)
		sizes = append(sizes, n+1) // and its comma
		total += n + 1
	}
	doc.Items = nil
	// The reply without its items, and `,"items":[]` with room to spare.
	room := proto.MaxMessage - len(proto.OKReply(id, AgentReply{Doc: doc}).Body) - 32
	drop := 0
	for drop < len(items) && total > room {
		total -= sizes[drop]
		drop++
	}
	if drop < len(items) {
		doc.Items = items[drop:]
	}
	doc.Omitted += drop
	share := agentTextMax
	for {
		m := proto.OKReply(id, AgentReply{Doc: doc})
		if len(m.Body) <= proto.MaxMessage {
			return m
		}
		switch {
		case len(doc.Items) > 0:
			n := max(1, len(doc.Items)/8)
			doc.Items = doc.Items[n:]
			doc.Omitted += n
		case share > 0:
			share /= 2
			doc = cutAgentText(doc, share)
		case len(doc.Agents) > 0:
			doc.Agents = doc.Agents[:len(doc.Agents)/2]
		default:
			return m // cannot be: an empty doc is a few hundred bytes
		}
	}
}

// agentTextMax is where AgentReplyMsg starts cutting the strings of a doc
// that does not fit without its items: the longest of conv's bounds.
const agentTextMax = max(conv.MaxAgentTitle, conv.MaxAgentField, conv.MaxAgentErr, harness.MaxAgentLast)

// agentNameMax bounds each of the strings conv.Fit leaves whole, the cwd,
// server and tool of an item and the paths of its files, in an item of an
// agent's transcript that Fit could not bring to AgentItemMax.
const agentNameMax = 1 << 10

// fitAgentItem returns it cut to AgentItemMax and its length in JSON.
// conv.Fit cuts its texts; when that is not enough, what Fit leaves
// whole is cut too: its cwd, server and tool and the paths of its files
// to agentNameMax bytes each, then, of a change of more files than fit,
// the last files, half of them at a time. ok is false for an item still
// longer: its id or its turn alone are, which a cut would make name
// another item, and it is left out.
func fitAgentItem(it harness.Item) (_ harness.Item, n int, ok bool) {
	it, _ = conv.Fit(it, AgentItemMax)
	if n = jsonLen(it); n <= AgentItemMax {
		return it, n, true
	}
	it.Cwd = conv.CutText(it.Cwd, agentNameMax)
	it.Server = conv.CutText(it.Server, agentNameMax)
	it.Tool = conv.CutText(it.Tool, agentNameMax)
	it.Files = slices.Clone(it.Files)
	for i := range it.Files {
		f := &it.Files[i]
		f.Path, f.MovePath = conv.CutText(f.Path, agentNameMax), conv.CutText(f.MovePath, agentNameMax)
	}
	n = jsonLen(it)
	for n > AgentItemMax && len(it.Files) > 1 {
		it.Files = it.Files[:len(it.Files)/2]
		n = jsonLen(it)
	}
	return it, n, n <= AgentItemMax
}

// cutAgentText returns doc with its title, its phases and the strings of
// its agents but their ids cut to n bytes; doc's own slices are not
// changed.
func cutAgentText(doc harness.AgentDoc, n int) harness.AgentDoc {
	doc.Title = conv.CutText(doc.Title, n)
	doc.Phases = slices.Clone(doc.Phases)
	for i := range doc.Phases {
		doc.Phases[i] = conv.CutText(doc.Phases[i], n)
	}
	doc.Agents = slices.Clone(doc.Agents)
	for i := range doc.Agents {
		a := &doc.Agents[i]
		a.Label, a.Phase = conv.CutText(a.Label, n), conv.CutText(a.Phase, n)
		a.Type, a.Model = conv.CutText(a.Type, n), conv.CutText(a.Model, n)
		a.Result, a.Err = conv.CutText(a.Result, n), conv.CutText(a.Err, n)
	}
	return doc
}

// Tool is a call of a devtools tool by the MCP process of the harness:
// the tool's name, its arguments as the harness sent them (a JSON object;
// nil is {}), and the _meta the harness added to its tools/call, which the
// host logs and never takes as an identity: the caller is the
// conversation whose credential opened the connection.
type Tool struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
}

func (Tool) Type() string { return TypeTool }

// ToolReply is the ok reply to Tool: Text is what the model reads, Result
// the same result as a JSON object (the MCP structuredContent), and
// IsError marks a tool that failed, its reason in Text, which the model
// reads as the call's result. Arguments that do not fit the tool, and a
// name that is no tool, are an err of code invalid instead: the caller's
// error, not the tool's. A reply fits the wire: a tool's output is bounded
// far below proto.MaxMessage (section 9, "Bounded reads").
type ToolReply struct {
	Text    string          `json:"text"`
	Result  json.RawMessage `json:"result,omitempty"`
	IsError bool            `json:"isError,omitempty"`
}

// Notify tells the parent's host that the turn Turn of the conversation
// Child has ended, or, with Asking set, that Child waits on the user for
// the request of that id, and asks it to queue a note of it. It carries no
// text of the turn or the request: whatever the note says, the parent
// reads from the child's record. A host older than Asking takes such a
// Notify for one of no turn, and refuses it.
type Notify struct {
	Child  string          `json:"child"`
	Turn   harness.TurnRef `json:"turn"`
	Asking string          `json:"asking,omitempty"`
}

func (Notify) Type() string { return TypeNotify }

// NotifyReply is the ok reply to Notify: Queued says that the parent
// queued the note; Reason, one of the Notify reasons, says why not
// otherwise.
type NotifyReply struct {
	Queued bool   `json:"queued"`
	Reason string `json:"reason,omitempty"`
}

// The reasons of a NotifyReply that queued nothing.
const (
	// NotifyBusy: the parent was not idle (a turn running or about to
	// start, a queued message, a waiting request, a switch), and the note
	// is dropped rather than held.
	NotifyBusy = "busy"
	// NotifyNotChild: the child's record is not there, or does not name
	// the parent as the conversation to notify.
	NotifyNotChild = "not-child"
	// NotifyNoTurn: the turn is not the last turn the child's record
	// keeps, under its ref or one of its other refs.
	NotifyNoTurn = "no-turn"
	// NotifyNoted: the parent queued a note of that turn already, asked
	// under any of its refs, or of that request; each is noted once.
	NotifyNoted = "noted"
	// NotifyNoRequest: the request is not the one the child's record says
	// it waits on the user for, or the child no longer waits.
	NotifyNoRequest = "no-request"
)

// Turn asks how the turn of a ref stands: the ref ai.send returned for a
// message, or "" for the conversation's latest turn, which a queued message
// that was taken back is not. It never waits.
type Turn struct {
	Turn harness.TurnRef `json:"turn,omitempty"`
}

func (Turn) Type() string { return TypeTurn }

// TurnState is where a turn stands, as conversation_status reports it.
type TurnState string

const (
	// TurnWorking: the turn runs, or its message is queued or on its way
	// to a turn that has not started.
	TurnWorking TurnState = "working"
	// TurnNeedsYou: a request of the harness waits during the turn, or
	// the conversation is blocked on one while the turn has not ended.
	TurnNeedsYou TurnState = "needs_you"
	// TurnIdle: the turn has ended; TurnStatus says how.
	TurnIdle TurnState = "idle"
	// TurnEnded: the harness ended before the turn did.
	TurnEnded TurnState = "ended"
)

// TurnReply is the ok reply to Turn. Turn is the ref it answers for, the
// one asked for or, for "", the latest turn's. TurnStatus and Err say how
// a turn that is idle ended. FinalMessage is the turn's last agent item of
// phase final (codex final_answer, claude result.result), cut to FinalMax
// bytes and marked FinalTruncated when it was longer; Usage is the turn's
// usage as the harness last reported it during the turn. PendingQuestion
// is the first request that waits during the turn, cut (CutPending). So a
// reply is bounded far below proto.MaxMessage, whatever the turn said.
type TurnReply struct {
	Status          TurnState          `json:"status"`
	Turn            harness.TurnRef    `json:"turn"`
	TurnStatus      harness.TurnStatus `json:"turn_status,omitempty"`
	Err             string             `json:"err,omitempty"`
	FinalMessage    string             `json:"final_message,omitempty"`
	FinalTruncated  bool               `json:"final_truncated,omitempty"`
	Usage           *harness.Usage     `json:"usage,omitempty"`
	PendingQuestion *Pending           `json:"pending_question,omitempty"`
}

// Pending is a request of the harness as ai.turn reports it: what it is
// and what it asks, cut by CutPending, which marks it Truncated when it
// cut anything.
type Pending struct {
	Kind      harness.RequestKind `json:"kind"`
	Title     string              `json:"title,omitempty"`
	Text      string              `json:"text,omitempty"`
	Questions []harness.Question  `json:"questions,omitempty"`
	Truncated bool                `json:"truncated,omitempty"`
	// Request and Token are the id and the token of the request, so that
	// whoever reads it here can answer it (FeatureRequestToken); "" from a
	// host that does not name the feature. CutPending leaves both to the
	// host.
	Request string `json:"request,omitempty"`
	Token   string `json:"token,omitempty"`
}

// FinalMax bounds the final message of a TurnReply, in bytes: enough for
// the answer a parent reads, small against the wire; the whole message is
// in the child's transcript.
const FinalMax = 16 << 10

// TurnErrMax bounds the Err of a TurnReply, in bytes.
const TurnErrMax = 4 << 10

// The bounds of CutPending. A Pending holds at most pendingQuestions
// questions of at most pendingOptions options each, so that with the
// texts cut its JSON stays below about 300 KiB even where JSON spells
// every byte in six, and a TurnReply far below proto.MaxMessage.
const (
	pendingTitle     = 512
	pendingText      = 4 << 10
	pendingQuestions = 8
	pendingQText     = 1 << 10
	pendingShort     = 256 // an id, a header, an option's label or description
	pendingOptions   = 8
)

// CutFinal cuts a final message to FinalMax bytes, at a UTF-8 boundary,
// and reports whether it cut it.
func CutFinal(s string) (string, bool) {
	if len(s) <= FinalMax {
		return s, false
	}
	return conv.CutText(s, FinalMax), true
}

// CutPending returns r as a Pending, every text cut to its bound and the
// questions and options beyond their counts left out. r is not changed.
func CutPending(r harness.Request) Pending {
	p := Pending{Kind: r.Kind}
	cut := func(s string, n int) string {
		if len(s) > n {
			p.Truncated = true
			return conv.CutText(s, n)
		}
		return s
	}
	p.Title = cut(r.Title, pendingTitle)
	p.Text = cut(r.Text, pendingText)
	qs := r.Questions
	if len(qs) > pendingQuestions {
		qs, p.Truncated = qs[:pendingQuestions], true
	}
	for _, q := range qs {
		c := q
		c.ID = cut(q.ID, pendingShort)
		c.Header = cut(q.Header, pendingShort)
		c.Text = cut(q.Text, pendingQText)
		opts := q.Options
		if len(opts) > pendingOptions {
			opts, p.Truncated = opts[:pendingOptions], true
		}
		c.Options = nil
		for _, o := range opts {
			c.Options = append(c.Options, harness.Option{Label: cut(o.Label, pendingShort), Description: cut(o.Description, pendingShort)})
		}
		p.Questions = append(p.Questions, c)
	}
	return p
}

// envelopeRoom is what the envelope of a message takes besides its
// payload, with room to spare: {"t":"ai.event","event":{...}} and the
// members of conv.Event.
const envelopeRoom = 4 << 10

// StateItemMax bounds every item of a StateReply before the oldest are
// dropped: a snapshot is for drawing, and the view reads a cut item whole
// when it shows it.
const StateItemMax = 64 << 10

// QueueTextMax bounds the text of every queued message in an event or a
// snapshot: a view draws a queued message as a line or two, and the
// harness gets the whole text from the host, never from the wire.
const QueueTextMax = 64 << 10

// fitQueue returns q with every text cut, at a UTF-8 boundary, to
// QueueTextMax and to an equal share of budget, so that the JSON of what
// it returns takes at most budget bytes, and whether it cut anything. JSON
// spells a control byte in six, so a share that is still too much is
// halved until it is nothing; messages so many that their refs alone do
// not fit lose their last half, again until they fit. q itself is not
// changed.
func fitQueue(q []conv.Queued, budget int) ([]conv.Queued, bool) {
	out := slices.Clone(q)
	cut := false
	share := QueueTextMax
	if n := len(out); n > 0 {
		share = min(share, budget/(2*n))
	}
	for {
		for i := range out {
			if len(out[i].Text) > share {
				out[i].Text = conv.CutText(out[i].Text, share)
				cut = true
			}
		}
		if len(out) == 0 || jsonLen(out) <= budget {
			return out, cut
		}
		if share > 0 {
			share /= 2
		} else {
			out, cut = out[:len(out)/2], true
		}
	}
}

func jsonLen(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// EncodeEvent builds the ai.event message of ev, cut to fit
// proto.MaxMessage, and marks a cut event Truncated:
//
//   - of a harness event, an item, a delta's text or a request's text and
//     schema is cut; one that still does not fit is replaced by a notice
//     of code too_large, which cannot happen for the events the drivers
//     emit;
//   - of a queue event, the texts of the messages are cut (fitQueue);
//   - any other event that does not fit becomes one of kind resync, after
//     which the view takes the snapshot, which FitState makes fit.
//
// So every event the host streams reaches the view in one form or another,
// and the event pump never meets a message it cannot write.
func EncodeEvent(ev conv.Event) proto.Msg {
	m := proto.Encode(Event{Event: ev})
	if len(m.Body) <= proto.MaxMessage {
		return m
	}
	budget := proto.MaxMessage - envelopeRoom
	switch {
	case ev.Harness != nil:
		// Cut below.
	case ev.Kind == conv.KindQueue:
		ev.Queue, _ = fitQueue(ev.Queue, budget)
		ev.Truncated = true
		if m = proto.Encode(Event{Event: ev}); len(m.Body) <= proto.MaxMessage {
			return m
		}
		fallthrough
	default:
		return proto.Encode(Event{Event: conv.Event{Kind: conv.KindResync}})
	}
	he := *ev.Harness
	switch {
	case he.Item != nil:
		it, _ := conv.Fit(*he.Item, budget)
		he.Item = &it
	case he.Delta != nil:
		d := *he.Delta
		d.Text = conv.CutText(d.Text, budget/6)
		he.Delta = &d
	case he.Request != nil:
		r := *he.Request
		r.Text = conv.CutText(r.Text, budget/12)
		r.Schema = conv.CutText(r.Schema, budget/12)
		he.Request = &r
	}
	ev.Harness = &he
	ev.Truncated = true
	if m = proto.Encode(Event{Event: ev}); len(m.Body) <= proto.MaxMessage {
		return m
	}
	he = harness.Event{Seq: he.Seq, At: he.At, Kind: harness.KindNotice,
		Notice: &harness.Notice{Level: harness.NoticeWarn, Code: "too_large"}}
	ev.Harness = &he
	return proto.Encode(Event{Event: ev})
}

// FitState returns the reply to State for s: the queue fitted to a
// quarter of proto.MaxMessage (fitQueue), every item cut to StateItemMax,
// then the oldest items dropped, and counted in Omitted, until the reply
// fits proto.MaxMessage with id.
func FitState(id uint64, s conv.State) proto.Msg { return FitStateWithin(id, s, State{}) }

// FitStateWithin is FitState for a view that asked for less (State.Limit,
// State.Bytes): the oldest items beyond ask.Limit are left out first, then
// those that make the JSON of the items longer than ask.Bytes, and what
// remains is fitted to the wire as FitState does it. All that is left out
// is counted in Omitted and taken off History; the AtItem of a segment
// counts from the start of the conversation and stays. The requests are
// whole and the queue is cut whatever ask says.
func FitStateWithin(id uint64, s conv.State, ask State) proto.Msg {
	if ask.Limit > 0 && len(s.Items) > ask.Limit {
		dropFront(&s, len(s.Items)-ask.Limit) // before the clone: it copies what is sent alone
	}
	s = s.Clone()
	var queueCut bool
	s.Queue, queueCut = fitQueue(s.Queue, proto.MaxMessage/4)
	var cut []string
	for i, it := range s.Items {
		if c, ok := conv.Fit(it, StateItemMax); ok {
			s.Items[i] = c
			cut = append(cut, it.ID)
		}
	}
	if ask.Bytes > 0 {
		if n := itemsWithin(s.Items, max(ask.Bytes, MinStateBytes)); n < len(s.Items) {
			cut = dropCut(cut, s.Items[:len(s.Items)-n])
			dropFront(&s, len(s.Items)-n)
		}
	}
	for {
		m := proto.OKReply(id, StateReply{State: s, Cut: cut, QueueCut: queueCut})
		if len(m.Body) <= proto.MaxMessage || len(s.Items) == 0 {
			return m
		}
		drop := max(1, len(s.Items)/8)
		cut = dropCut(cut, s.Items[:drop])
		dropFront(&s, drop)
	}
}

// itemsWithin returns how many of the newest items have at most bytes of
// JSON together, the commas between them counted.
func itemsWithin(items []harness.Item, bytes int) int {
	n := 0
	for i := len(items) - 1; i >= 0; i-- {
		b, err := json.Marshal(items[i])
		if bytes -= len(b) + 1; err != nil || bytes < 0 {
			break
		}
		n++
	}
	return n
}

// dropFront leaves out the n oldest items of s and counts them.
func dropFront(s *conv.State, n int) {
	s.Items = s.Items[n:]
	s.Omitted += n
	s.History = max(0, s.History-n)
}

// dropCut returns cut without the ids of the items gone.
func dropCut(cut []string, gone []harness.Item) []string {
	ids := make(map[string]bool, len(gone))
	for _, it := range gone {
		ids[it.ID] = true
	}
	return slices.DeleteFunc(cut, func(id string) bool { return ids[id] })
}

// ItemJSON is one snapshot of an item as ai.item sends it: its JSON and
// the SHA-256 of that JSON, which names the snapshot.
type ItemJSON struct {
	ID   string
	Data []byte
	Sum  string
}

// EncodeItem returns the snapshot of it that ai.item sends.
func EncodeItem(it harness.Item) (ItemJSON, error) {
	b, err := json.Marshal(it)
	if err != nil {
		return ItemJSON{}, err
	}
	sum := sha256.Sum256(b)
	return ItemJSON{ID: it.ID, Data: b, Sum: hex.EncodeToString(sum[:])}, nil
}

// Chunk returns the reply to Item for this snapshot, from offset on.
func (j ItemJSON) Chunk(offset int64) (ItemReply, error) {
	if offset < 0 || offset > int64(len(j.Data)) {
		return ItemReply{}, fmt.Errorf("wire: offset %d outside the item's %d bytes", offset, len(j.Data))
	}
	end := min(offset+ItemChunk, int64(len(j.Data)))
	return ItemReply{ID: j.ID, Offset: offset, Total: int64(len(j.Data)), Sum: j.Sum, Data: j.Data[offset:end]}, nil
}

// Last reports whether r, a reply of this snapshot, holds its end.
func (j ItemJSON) Last(r ItemReply) bool { return r.Offset+int64(len(r.Data)) == int64(len(j.Data)) }

// ItemChunkOf returns the reply to Item for the JSON of it, from offset
// on.
func ItemChunkOf(it harness.Item, offset int64) (ItemReply, error) {
	j, err := EncodeItem(it)
	if err != nil {
		return ItemReply{}, err
	}
	return j.Chunk(offset)
}

// Error is an err reply of the host.
type Error struct {
	Code, Text string
}

func (e *Error) Error() string { return "wire: " + e.Code + ": " + e.Text }

// ErrClosed is what the calls of a Client return once its connection has
// ended.
var ErrClosed = errors.New("wire: the connection has ended")

// EventBuffer is the buffer of a Client's events. One goroutine reads the
// connection in order, events and replies alike, and it never waits for
// the reader of Events: when an event finds the buffer full, the events
// buffered are dropped and one event of kind resync takes their place, as
// the host's own queue does (conv.Sub). So a caller that stops reading
// Events still gets its replies, and Close still ends the connection.
const EventBuffer = 256

// Client is a connection to a host's endpoint. Its calls are safe for
// concurrent use; the events after Watch arrive on Events.
type Client struct {
	conn net.Conn

	// wsem lets one message at a time be written; a caller waits for it
	// only as long as its context lets it (write).
	wsem chan struct{}

	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan proto.Msg
	err     error // why the connection ended; set before done is closed

	events chan conv.Event
	done   chan struct{}
}

// Dial connects to the endpoint at path. It does not say hello.
func Dial(ctx context.Context, path string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return NewClient(conn), nil
}

// NewClient speaks the family over conn and starts reading it.
func NewClient(conn net.Conn) *Client {
	c := &Client{
		conn:    conn,
		wsem:    make(chan struct{}, 1),
		pending: map[uint64]chan proto.Msg{},
		events:  make(chan conv.Event, EventBuffer),
		done:    make(chan struct{}),
	}
	go c.read()
	return c
}

// Events returns the events the host streams after Watch. It is closed
// when the connection ends.
func (c *Client) Events() <-chan conv.Event { return c.events }

// Done is closed when the connection has ended; Err then says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, nil while it lasts.
func (c *Client) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close ends the connection.
func (c *Client) Close() error { return c.conn.Close() }

// read reads the connection until it ends. Every way the host can end it
// is ErrClosed: an orderly close is EOF, a close by Close is
// net.ErrClosed, and a host that closes with a request of the client
// still unread (a refused peer, an endpoint that stops while a request is
// in flight) is EOF on macOS but ECONNRESET on Linux, whose unix sockets
// reset the peer when unread data is dropped (seen in P1 on Linux 6.18).
func (c *Client) read() {
	var err error
	defer func() {
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) ||
			errors.Is(err, syscall.ECONNRESET) {
			err = ErrClosed
		}
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.events)
		close(c.done)
	}()
	for {
		var m proto.Msg
		if m, err = proto.ReadMsg(c.conn); err != nil {
			return
		}
		if m.T == TypeEvent && m.ID == 0 {
			var ev Event
			if err = m.Decode(&ev); err != nil {
				return
			}
			c.deliver(ev.Event)
			continue
		}
		if _, ok := proto.AsReply(m); !ok || m.ID == 0 {
			continue // a message of a later version
		}
		c.mu.Lock()
		ch := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

// deliver puts ev in the buffer of Events without waiting. A full buffer
// is emptied and given one event of kind resync instead, ev included in
// what is dropped: the snapshot the reader takes on the resync has it. Only
// the goroutine of read sends on events, so once it has emptied the buffer
// the send of the resync finds room.
func (c *Client) deliver(ev conv.Event) {
	select {
	case c.events <- ev:
		return
	default:
	}
	for len(c.events) > 0 {
		select {
		case <-c.events:
		default: // the caller took the last one meanwhile
		}
	}
	c.events <- conv.Event{Kind: conv.KindResync}
}

// Call sends req with a new id and waits for its reply, which it decodes
// into reply when reply is not nil. An err reply is an *Error. ctx bounds
// the whole call, the wait to write and the write included. When ctx ends
// after a request that may wait in the host was written (mayWait), Call
// sends ai.cancel for it without waiting, so that the host gives it up as
// well.
func (c *Client) Call(ctx context.Context, req proto.Typed, reply any) error {
	ch := make(chan proto.Msg, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	if err := c.write(ctx, proto.Request(id, req)); err != nil {
		forget()
		return err
	}
	select {
	case m := <-ch:
		r, _ := proto.AsReply(m)
		if !r.OK {
			return &Error{Code: r.Code, Text: r.Text}
		}
		if reply != nil {
			return m.Decode(reply)
		}
		return nil
	case <-c.done:
		forget()
		return c.Err()
	case <-ctx.Done():
		forget()
		if mayWait(req.Type()) {
			go c.cancel(id)
		}
		return ctx.Err()
	}
}

// mayWait reports whether a request of type t may wait in the host, and so
// is given up with ai.cancel: ai.send and the control calls wait for a
// switch to end, ai.switch for the running turn, ai.agent for the harness
// to read a transcript, ai.unqueue for a switch that swaps the harness, and
// ai.stopagent for the harness to take the stop.
func mayWait(t string) bool {
	switch t {
	case TypeSend, TypeSwitch, TypeModel, TypeCompact, TypeCommand, TypeComplete, TypeAgent, TypeRewind, TypeFork, TypeUnqueue, TypeStopAgent:
		return true
	}
	return false
}

// cancelWait bounds the write of an ai.cancel: a host that has not read
// it by then is not reading at all, and the connection is closed.
const cancelWait = 5 * time.Second

// cancel sends ai.cancel for the request id under a fresh id whose reply
// nobody waits for: read drops a reply without a caller.
func (c *Client) cancel(id uint64) {
	ctx, stop := context.WithTimeout(context.Background(), cancelWait)
	defer stop()
	c.mu.Lock()
	c.next++
	cid := c.next
	c.mu.Unlock()
	c.write(ctx, proto.Request(cid, Cancel{Request: id}))
}

// longAgo is a write deadline in the past: it makes a write that blocks
// return at once.
var longAgo = time.Unix(1, 0)

// write writes m once no other message is being written, waiting for that
// and for the write itself no longer than ctx lasts. A write that ctx cut
// short after some of the frame went out has left the stream without a
// frame boundary, so the connection is closed then; one that wrote nothing
// leaves the connection as it was. A connection that cannot be written to
// otherwise is over, whether its reader has seen the end yet or not, and
// is closed too. Every error but the end of ctx is ErrClosed.
func (c *Client) write(ctx context.Context, m proto.Msg) error {
	select {
	case c.wsem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.Err()
	}
	defer func() { <-c.wsem }()
	if err := ctx.Err(); err != nil {
		return err
	}
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		c.conn.SetWriteDeadline(longAgo)
		close(fired)
	})
	w := &countWriter{w: c.conn}
	err := proto.WriteMsg(w, m)
	if !stop() {
		// ctx ended during the write: the deadline it set is undone for
		// the next writer, once it is set.
		<-fired
		c.conn.SetWriteDeadline(time.Time{})
		if err != nil && w.n == 0 {
			return ctx.Err()
		}
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, proto.ErrTooLarge) || errors.Is(err, proto.ErrMalformed) {
		return err // nothing was written
	}
	c.conn.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %v", ErrClosed, err)
}

// countWriter counts the bytes written through it.
type countWriter struct {
	w io.Writer
	n int
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += n
	return n, err
}

// Hello says hello as a view and returns the host's welcome.
func (c *Client) Hello(ctx context.Context) (Welcome, error) {
	var w Welcome
	err := c.Call(ctx, Hello{Version: Version, Role: RoleView}, &w)
	return w, err
}

// HelloTool says hello as the devtools MCP process with its credential and
// returns the host's welcome. A credential the host does not take now is
// an *Error of code CodeCredential.
func (c *Client) HelloTool(ctx context.Context, credential string) (Welcome, error) {
	var w Welcome
	err := c.Call(ctx, Hello{Version: Version, Role: RoleTool, Credential: credential}, &w)
	return w, err
}

// Tool runs a tool in the host. The end of ctx returns at once; the caller
// then closes the connection, which cancels the call in the host.
func (c *Client) Tool(ctx context.Context, t Tool) (ToolReply, error) {
	var r ToolReply
	err := c.Call(ctx, t, &r)
	return r, err
}

// ErrTurnUnsupported is what Turn returns, together with the host's
// *Error, when the host is older than ai.turn and answers it with the
// code unsupported: the caller says that the host cannot tell, rather
// than that the turn is unknown.
var ErrTurnUnsupported = errors.New("wire: the host is older than ai.turn and cannot tell how a turn stands")

// Turn returns how the turn of ref stands, "" for the latest turn. A ref
// the host does not keep is an *Error of code CodeNoTurn; a host older
// than ai.turn is ErrTurnUnsupported.
func (c *Client) Turn(ctx context.Context, ref harness.TurnRef) (TurnReply, error) {
	var r TurnReply
	err := c.Call(ctx, Turn{Turn: ref}, &r)
	var we *Error
	if errors.As(err, &we) && we.Code == proto.CodeUnsupported {
		return TurnReply{}, fmt.Errorf("%w: %w", ErrTurnUnsupported, err)
	}
	return r, err
}

// Notify asks the parent's host to queue a note of the turn turn of the
// conversation child; the reply says whether it did.
func (c *Client) Notify(ctx context.Context, child string, turn harness.TurnRef) (NotifyReply, error) {
	var r NotifyReply
	err := c.Call(ctx, Notify{Child: child, Turn: turn}, &r)
	return r, err
}

// NotifyAsking asks the parent's host to queue a note that the
// conversation child waits on the user for the request of id request
// (Notify.Asking); the reply says whether it did.
func (c *Client) NotifyAsking(ctx context.Context, child, request string) (NotifyReply, error) {
	var r NotifyReply
	err := c.Call(ctx, Notify{Child: child, Asking: request}, &r)
	return r, err
}

// State returns the snapshot.
func (c *Client) State(ctx context.Context) (StateReply, error) {
	return c.StateWithin(ctx, State{})
}

// StateWithin returns the snapshot within the bounds of ask, which a host
// without FeatureStateLimit ignores.
func (c *Client) StateWithin(ctx context.Context, ask State) (StateReply, error) {
	var r StateReply
	err := c.Call(ctx, ask, &r)
	return r, err
}

// Watch subscribes to the events, which then arrive on Events.
func (c *Client) Watch(ctx context.Context) error { return c.Call(ctx, Watch{}, nil) }

// Send sends a user message.
func (c *Client) Send(ctx context.Context, in harness.Input) (harness.TurnRef, error) {
	paths, err := ImagePaths(in.Images)
	if err != nil {
		return "", err
	}
	var r SendReply
	err = c.Call(ctx, Send{Text: in.Text, Images: paths, Delivery: in.Delivery}, &r)
	return r.Ref, err
}

// SendClient sends a user message under the sender's own id of it
// (Send.Client), which a repeat after a lost reply never sends twice. The
// caller looks at Welcome.Features for FeatureClientID first: a host without
// it sends the message as often as it is asked to. An err of CodeUncertain
// or CodeClientTooOld says that nothing was sent now; after any other err of
// the host the message was not sent at all.
func (c *Client) SendClient(ctx context.Context, in harness.Input, client string) (harness.TurnRef, error) {
	paths, err := ImagePaths(in.Images)
	if err != nil {
		return "", err
	}
	var r SendReply
	err = c.Call(ctx, Send{Text: in.Text, Images: paths, Delivery: in.Delivery, Client: client}, &r)
	return r.Ref, err
}

// Answer answers the request with this id.
func (c *Client) Answer(ctx context.Context, requestID string, a harness.Answer) error {
	return c.Call(ctx, Answer{Request: requestID, Answers: a.Answers, Decision: a.Decision, Content: a.Content, Message: a.Message}, nil)
}

// AnswerToken answers the request of this token (Answer.Token), which the
// caller sends only to a host of FeatureRequestToken; requestID is the
// request's id, for the reader of a log alone. An err of CodeSuperseded
// says that the request is no longer open.
func (c *Client) AnswerToken(ctx context.Context, requestID, token string, a harness.Answer) error {
	return c.Call(ctx, Answer{Request: requestID, Answers: a.Answers, Decision: a.Decision, Content: a.Content, Message: a.Message, Token: token}, nil)
}

// Interrupt ends the running turn.
func (c *Client) Interrupt(ctx context.Context, cancelQueued bool) error {
	return c.Call(ctx, Interrupt{CancelQueued: cancelQueued}, nil)
}

// Switch moves the conversation to another harness and returns once the
// new harness runs. ctx bounds the wait; its deadline goes to the host as
// WaitMS and bounds the host's wait for a running turn there, and its end
// sends ai.cancel (Call), which gives up a switch that still waits for one
// while the connection goes on, as closing the client does too.
func (c *Client) Switch(ctx context.Context, to conv.SwitchTo) error {
	r := Switch{Harness: to.Harness, Model: to.Model, Interrupt: to.Interrupt}
	if d, ok := ctx.Deadline(); ok {
		r.WaitMS = max(1, time.Until(d).Milliseconds())
	}
	return c.Call(ctx, r, nil)
}

// Rewind takes the conversation back to before a user message and returns
// once it goes on; the end of ctx sends ai.cancel (Call), which gives up a
// rewind that still waits for the interrupt of a running turn.
func (c *Client) Rewind(ctx context.Context, to conv.RewindTo) error {
	return c.Call(ctx, Rewind{Item: to.Item, Interrupt: to.Interrupt}, nil)
}

// Fork makes a new conversation of this one and returns its id.
func (c *Client) Fork(ctx context.Context, at conv.ForkAt) (string, error) {
	var r ForkReply
	err := c.Call(ctx, Fork{Item: at.Item}, &r)
	return r.Conversation, err
}

// SetTitle renames the conversation.
func (c *Client) SetTitle(ctx context.Context, title string) error {
	return c.Call(ctx, Title{Title: title}, nil)
}

// Unqueue takes the queued message of ref back from the harness and
// returns it as the host gave it back. The end of ctx gives the call up
// in the host too (Call).
func (c *Client) Unqueue(ctx context.Context, ref harness.TurnRef) (harness.Input, error) {
	var r UnqueueReply
	if err := c.Call(ctx, Unqueue{Ref: ref}, &r); err != nil {
		return harness.Input{}, err
	}
	in := harness.Input{Text: r.Text}
	for _, p := range r.Images {
		in.Images = append(in.Images, harness.Image{Path: p})
	}
	return in, nil
}

// StopAgent stops the agent of the running subagent item with this id.
func (c *Client) StopAgent(ctx context.Context, item string) error {
	return c.Call(ctx, StopAgent{Item: item}, nil)
}

// SetModel sets the model and the effort of the next turns. The end of ctx
// gives the call up in the host too (Call).
func (c *Client) SetModel(ctx context.Context, model, effort string) error {
	return c.Call(ctx, Model{Model: model, Effort: effort}, nil)
}

// Compact asks the harness to compact its context.
func (c *Client) Compact(ctx context.Context) error { return c.Call(ctx, Compact{}, nil) }

// Command runs one of the harness's slash commands.
func (c *Client) Command(ctx context.Context, name, args string) error {
	return c.Call(ctx, Command{Name: name, Args: args}, nil)
}

// Complete returns the files an @ mention may complete prefix to, as the
// host cut them.
func (c *Client) Complete(ctx context.Context, prefix string) ([]string, error) {
	var r CompleteReply
	err := c.Call(ctx, Complete{Prefix: prefix}, &r)
	return r.Paths, err
}

// Agent returns the transcript of the agent of the subagent item item,
// or of sub, an agent below it (conv.AgentReader), as the host cut it to
// fit.
func (c *Client) Agent(ctx context.Context, item, sub string) (harness.AgentDoc, error) {
	var r AgentReply
	if err := c.Call(ctx, Agent{Item: item, Sub: sub}, &r); err != nil {
		return harness.AgentDoc{}, err
	}
	return r.Doc, nil
}

// MaxItem bounds the whole item Item reads: the item log cuts items to a
// megabyte, the host holds them whole, and one tool output of more than
// 64 MiB (the longest line a driver reads) cannot be.
const MaxItem = 64 << 20

// itemTries bounds how often Item starts a read over because the item
// changed under it: the host keeps the snapshot of a read in progress, so
// only two reads of the same connection at once can make it start over.
const itemTries = 4

// Item reads the whole item with this id, chunk by chunk, every chunk of
// the same snapshot (see Item, the request).
func (c *Client) Item(ctx context.Context, id string) (harness.Item, error) {
	for try := 1; ; try++ {
		it, err := c.item(ctx, id)
		var we *Error
		if errors.As(err, &we) && we.Code == CodeChanged && try < itemTries {
			continue
		}
		return it, err
	}
}

func (c *Client) item(ctx context.Context, id string) (harness.Item, error) {
	var buf []byte
	sum := ""
	for {
		var r ItemReply
		if err := c.Call(ctx, Item{ID: id, Offset: int64(len(buf)), Sum: sum}, &r); err != nil {
			return harness.Item{}, err
		}
		if r.Offset != int64(len(buf)) || r.Total > MaxItem || r.Total < r.Offset+int64(len(r.Data)) || sum != "" && r.Sum != sum {
			return harness.Item{}, fmt.Errorf("wire: a chunk of the item %s at %d of %d", id, r.Offset, r.Total)
		}
		sum = r.Sum
		buf = append(buf, r.Data...)
		if int64(len(buf)) == r.Total {
			break
		}
		if len(r.Data) == 0 {
			return harness.Item{}, fmt.Errorf("wire: an empty chunk of the item %s at %d", id, r.Offset)
		}
	}
	if got := sha256.Sum256(buf); hex.EncodeToString(got[:]) != sum {
		return harness.Item{}, fmt.Errorf("wire: the chunks of the item %s do not make its snapshot", id)
	}
	var it harness.Item
	if err := json.Unmarshal(buf, &it); err != nil {
		return harness.Item{}, fmt.Errorf("wire: the item %s: %w", id, err)
	}
	return it, nil
}
