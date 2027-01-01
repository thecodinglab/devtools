// Package conv is what a view of devtools ai talks to: the Conversation
// interface of section 2 of docs/ai-plan.md ("Host and views"), the
// snapshot a view draws from, and the events that keep the snapshot
// current. A Conversation has two implementations: the local one, in the
// process of the host (internal/ai/host), and from P3 on a remote one over
// the host's unix endpoint (internal/ai/wire). Both look the same to the
// view.
//
// The events of a view wrap the normalized events of the harness
// (internal/ai/harness) with what only the host knows: its status
// (working, blocked, idle, ended), the conversation's title and the
// messages the user has queued. The host numbers them from 1 without gaps,
// independently of the harness's own numbering, which starts again with
// every harness session.
//
// Every subscriber reads from a bounded queue of its own (Sub). A view
// that falls behind is never waited for and never makes the host grow:
// once its queue is full, what it holds is dropped and the view is told to
// resync, which means taking a new Snapshot and going on from there.
//
// The package imports the standard library and internal/ai/harness only.
package conv

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

// Status is the host's status of a conversation, as OSC 7501 reports it to
// the pane (section 6, Status) and as the hub shows it.
type Status string

const (
	// Working: a turn runs, or a message was sent and its turn has not
	// started yet, or messages wait in the queue.
	Working Status = "working"
	// Blocked: a question or another request waits for the user.
	Blocked Status = "blocked"
	// Idle: nothing runs and nothing waits.
	Idle Status = "idle"
	// Ended: the harness has ended and the host is gone or going.
	Ended Status = "ended"
)

// Queued is one message the user sent with harness.Queue while a turn ran:
// the driver holds it until the turn ends. Ref is what Send returned for
// it; the message leaves the queue when a turn starts with that ref or
// ends covering it, when the driver drops it with a notice that carries
// the ref (harness.Notice.Ref), or when an interrupt cancels the queue.
type Queued struct {
	Ref  harness.TurnRef `json:"ref"`
	Text string          `json:"text"`
}

// Conversation is the interface of section 2 the view talks to. Its
// methods are safe for concurrent use. After the conversation has ended,
// Subscribe returns an ended Sub, Snapshot the final state, and the other
// methods ErrEnded.
type Conversation interface {
	// Subscribe returns a bounded queue of the events from now on. The
	// caller closes it when it is done with it.
	Subscribe() *Sub
	// Snapshot returns the state with every event up to State.Seq folded
	// in. A view that subscribed first skips the events with a Seq up to
	// that one.
	Snapshot() State
	// Send delivers a user message (harness.Session.Send).
	Send(ctx context.Context, in harness.Input) (harness.TurnRef, error)
	// Answer answers the request with this id.
	Answer(ctx context.Context, requestID string, a harness.Answer) error
	// Interrupt ends the running turn; cancelQueued also drops the queue.
	Interrupt(ctx context.Context, cancelQueued bool) error
	// Switch moves the conversation to another harness (section 5,
	// "Switching harness") and returns once the new harness runs. A turn
	// that runs is waited for, bounded by ctx, or interrupted first when
	// to.Interrupt is set. It returns ErrSameHarness for the harness that
	// runs, ErrNoHarness for a name that is none, and ErrSwitching while
	// another switch runs.
	Switch(ctx context.Context, to SwitchTo) error
	// Rewind takes the conversation back to before the user message
	// to.Item (section 5 of the plan, "Rewinding and forking"): that
	// message and every turn from its own on leave the conversation, its
	// item log and its views (an event of KindRewind), and the harness of
	// that message goes on from a fork of its session cut before it, or,
	// where its session cannot be cut there, from a new session that gets
	// the turns before it carried. The worktree is left as it is. A turn
	// that runs, or a queued message, makes it ErrBusy, unless
	// to.Interrupt is set: the turn is interrupted and the queue dropped
	// first. It returns ErrNotPrompt for an item that is no user message
	// the conversation holds, and ErrSwitching while a switch or another
	// rewind runs.
	Rewind(ctx context.Context, to RewindTo) error
	// Fork makes a new conversation of this one: its turns before the user
	// message at.Item, or all of them when at.Item is "", whose harness
	// goes on from a fork of the session cut there. It returns the new
	// conversation's id; nothing runs it until it is resumed. This
	// conversation is left as it is. A running turn or a queued message
	// makes it ErrBusy, an item that is no user message ErrNotPrompt.
	Fork(ctx context.Context, at ForkAt) (string, error)
	// SetTitle renames the conversation: its record keeps title in place
	// of the one its first message gave it, and every view gets an event
	// of KindTitle. The host takes the first line of title that is not
	// blank, without its control characters, cut to the length of a title
	// a first message gives; a title left empty by that is ErrNoTitle. The
	// harness is not told: the title is devtools's.
	SetTitle(ctx context.Context, title string) error
	// Item returns the whole item with this id, as the host holds it; the
	// events and the snapshot of a remote view carry items cut to fit the
	// wire.
	Item(ctx context.Context, id string) (harness.Item, error)

	// The four calls below pass through to the harness session that runs
	// the conversation (harness.Session's methods of the same names). While
	// a switch of harness runs they wait for its end, bounded by ctx, and
	// reach the harness that runs once it is over, as Send does. A harness
	// that does not offer one returns an error that is
	// errors.ErrUnsupported, over the wire too, so that a view can tell
	// "this harness cannot" from a failure.

	// SetModel sets the model and the effort of the next turns; "" keeps
	// either as it is.
	SetModel(ctx context.Context, model, effort string) error
	// Compact asks the harness to compact its context.
	Compact(ctx context.Context) error
	// Command runs one of the harness's own slash commands, name without
	// the slash.
	Command(ctx context.Context, name, args string) error
	// Complete lists the files an @ mention may complete prefix to: at most
	// MaxCompletions paths, each at most MaxCompletionPath bytes and
	// without control characters (CutCompletions).
	Complete(ctx context.Context, prefix string) ([]string, error)
}

// The bounds of what Complete returns. A view shows the completions in a
// short list and the user narrows the prefix for more; the paths come from
// the harness, which may return any number of them, of any length.
const (
	MaxCompletions    = 200
	MaxCompletionPath = 4 << 10
)

// CutCompletions returns paths made fit for a view and the wire: invalid
// UTF-8 replaced by U+FFFD, the control characters (C0, C1, DEL) and the
// bidirectional controls dropped, each path then cut to MaxCompletionPath
// bytes at a UTF-8 boundary, the paths left empty dropped, and at most the
// first MaxCompletions kept: 800 KiB at the most, a few KiB in practice.
// Where JSON spells every byte in six that may still be more than one
// message of the wire takes, so the wire drops the last paths until the
// reply fits (wire.CompleteReplyMsg). paths itself is not changed.
func CutCompletions(paths []string) []string {
	out := make([]string, 0, min(len(paths), MaxCompletions))
	for _, p := range paths {
		if len(out) == MaxCompletions {
			break
		}
		p = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				return -1
			}
			return r
		}, strings.ToValidUTF8(p, "\uFFFD"))
		if p = cutUTF8(p, MaxCompletionPath); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// SwitchTo is what the user chose for a switch of harness: the harness,
// its model ("" is the model the conversation last used with that
// harness, else the harness's default) and whether a running turn is
// interrupted rather than waited for.
type SwitchTo struct {
	Harness   harness.Name `json:"harness"`
	Model     string       `json:"model,omitempty"`
	Interrupt bool         `json:"interrupt,omitempty"`
}

// RewindTo is what the user chose for a rewind: the user message the
// conversation goes back to before, by its item id, and whether a running
// turn is interrupted, and the queue dropped, rather than refused.
type RewindTo struct {
	Item      string `json:"item"`
	Interrupt bool   `json:"interrupt,omitempty"`
}

// ForkAt is where a fork cuts the conversation: before the user message
// of the item id Item, or nowhere when Item is "".
type ForkAt struct {
	Item string `json:"item,omitempty"`
}

// Errors of a Conversation.
var (
	// ErrSameHarness is what Switch returns for the harness that runs.
	ErrSameHarness = errors.New("conv: the conversation runs on that harness already")
	// ErrNoHarness is what Switch returns for a name that is no harness.
	ErrNoHarness = errors.New("conv: no such harness")
	// ErrSwitching is what Switch returns while another switch runs.
	ErrSwitching = errors.New("conv: the conversation is switching harness already")
	// ErrEnded is what the methods of an ended conversation return.
	ErrEnded = errors.New("conv: the conversation has ended")
	// ErrNoItem is what Item returns for an id the host does not hold.
	ErrNoItem = errors.New("conv: no such item")
	// ErrBusy is what Rewind and Fork return while a turn runs or a
	// message waits in the queue.
	ErrBusy = errors.New("conv: a turn runs or a message is queued")
	// ErrNotPrompt is what Rewind and Fork return for an item that is no
	// user message of the conversation.
	ErrNotPrompt = errors.New("conv: not a message of the user in this conversation")
	// ErrNoTitle is what SetTitle returns for a title that holds nothing
	// but blanks and control characters.
	ErrNoTitle = errors.New("conv: the title is empty")
	// ErrNotQueued is what Unqueuer.Unqueue returns for a ref that is not
	// queued: its turn has started, it was steered into the running turn,
	// or it was never one of the queue.
	ErrNotQueued = errors.New("conv: the message is not queued: it went to the harness")
	// ErrSuperseded is what TokenAnswerer.AnswerToken returns when no open
	// request has the token: it was answered, withdrawn or replaced.
	ErrSuperseded = errors.New("conv: the question is no longer open")
	// ErrUncertain is what ClientSender.SendClient returns for a message
	// the harness may have got or not: the host ended while it handed the
	// message over, or the harness did. Nothing is sent again.
	ErrUncertain = errors.New("conv: the message may have been sent already")
	// ErrClientTooOld is what ClientSender.SendClient returns for an id
	// older than those the conversation still keeps, of which it cannot
	// tell whether its message was sent. Nothing is sent.
	ErrClientTooOld = errors.New("conv: the conversation no longer keeps the ids of that time")
	// ErrNoImage is what Send and ClientSender.SendClient return for a
	// message with an image whose file is not there. Nothing is sent.
	ErrNoImage = errors.New("conv: the file of an image is gone")
	// ErrBadClient is what ClientSender.SendClient returns for an id that
	// is neither a version 7 UUID nor the conversation's own id.
	ErrBadClient = errors.New("conv: not an id of a message")
)

// EventKind names the payload of an Event.
type EventKind string

const (
	KindHarness EventKind = "harness" // Harness: an event of the harness
	KindStatus  EventKind = "status"  // Status: the host's status changed
	KindTitle   EventKind = "title"   // Title: the title changed
	KindQueue   EventKind = "queue"   // Queue: the whole queue as it now is
	// KindSegment: Segment, the conversation moved to another harness
	// session (a switch); State.AddSegment folds it in.
	KindSegment EventKind = "segment"
	// KindRewind: Rewind, the conversation went back to before an item
	// (Conversation.Rewind); State.Rewind folds it in. The segment of the
	// session that goes on from there follows as an event of KindSegment.
	KindRewind EventKind = "rewind"
	// KindResync carries nothing: the subscriber fell behind, events were
	// dropped, and it must take a new Snapshot.
	KindResync EventKind = "resync"
)

// Event is one event of a conversation. Seq numbers the events of a host
// from 1 without gaps; a resync has none. Exactly the field Kind names is
// set. Truncated is set by internal/ai/wire on an event whose item or
// text it cut to fit the wire; the whole item is read with Item.
type Event struct {
	Seq       uint64         `json:"seq,omitempty"`
	Kind      EventKind      `json:"kind"`
	Harness   *harness.Event `json:"harness,omitempty"`
	Status    Status         `json:"status,omitempty"`
	Title     string         `json:"title,omitempty"`
	Queue     []Queued       `json:"queue,omitempty"`
	Segment   *Segment       `json:"segment,omitempty"`
	Rewind    *Rewind        `json:"rewind,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// Segment is where one harness session of the conversation begins, for
// the divider a view draws at a switch: the harness, the model that took
// over ("" when the harness's default was not reported yet) and AtItem,
// the number of items the conversation had before it, counting the items
// State dropped from the front (Omitted), so that the divider goes before
// Items[AtItem-Omitted]. A segment whose divider would go before the
// first item held is drawn at the top.
//
// Model is the model asked for, "" or an alias, until the session first
// reports the model it resolved; Reported is set then, and Model stays
// that model whatever the session reports later: a /model in the middle
// of the segment changes the session's model (State.Session), not the
// one the divider says took over at the switch.
//
// Restarted marks a segment that is no switch: the host started the same
// harness again after it exited or was ended (store.Segment.Restarted). A
// view draws no divider for it, and the state keeps the usage and the
// usage limit across it, which are the same harness's.
//
// Carried is what the switch carried to the session (harness.Carried,
// store.Segment.Carried), which the divider says after the harness and the
// model; nil for a segment no switch began.
type Segment struct {
	Harness   harness.Name     `json:"harness"`
	Model     string           `json:"model,omitempty"`
	Reported  bool             `json:"reported,omitempty"`
	AtItem    int              `json:"at_item"`
	Restarted bool             `json:"restarted,omitempty"`
	Carried   *harness.Carried `json:"carried,omitempty"`
}

// Rewind is where a rewind cut the conversation: before the item Item,
// which it dropped with every item first seen after it.
type Rewind struct {
	Item string `json:"item"`
}

// MaxSegments bounds the segments a State holds; beyond it the oldest are
// dropped. A segment is one switch, and a view draws dividers only for the
// items it holds, of which there are at most MaxItems.
const MaxSegments = 1000

// MCPFailedMax bounds the text State.MCPFailed keeps of a notice.
const MCPFailedMax = 4 << 10

// The ids of the notice that opens the item log of a conversation spawned
// with continue_from (section 7 of the plan): a compaction item, done,
// whose Text is the reference of the conversation it continues,
// "<source>:<id>". ContinuedID marks one that began with that
// conversation's newest turns carried, ForkedID one forked from its
// harness session. A view draws it as a divider that names the source;
// the carried context of a later switch, and of a conversation that
// continues this one, leaves it out, since the reference alone tells a
// model nothing.
const (
	ContinuedID = "devtools-continued"
	ForkedID    = "devtools-forked"
)

// IsContinuedNotice reports whether it is the notice of ContinuedID or of
// a fork (IsForkedNotice).
func IsContinuedNotice(it harness.Item) bool {
	return it.Type == harness.ItemCompaction && (it.ID == ContinuedID || IsForkedNotice(it))
}

// IsForkedNotice reports whether it is the notice of a fork: ForkedID, of a
// conversation spawned with fork, or ForkedID+"/"+<its own id>, of one the
// user forked from another (Conversation.Fork), whose item log goes on
// from the source's and may hold the notices of earlier forks.
func IsForkedNotice(it harness.Item) bool {
	return it.Type == harness.ItemCompaction && (it.ID == ForkedID || strings.HasPrefix(it.ID, ForkedID+"/"))
}

// NoteMark opens the text of every note the host of a conversation
// queues into it by itself, the note of a spawned child's turn (ai.notify,
// section 2 of the plan, "Results back to the parent"): the harness echoes
// the message back as a user item, and a view draws an item of that text
// (IsNote) as a note from devtools rather than as the user's. A user who
// types the mark gets the label too, which tells nobody anything false
// they did not write themselves.
const NoteMark = "[devtools note] "

// IsNote reports whether it is a user item whose text is a note the host
// queued (NoteMark).
func IsNote(it harness.Item) bool {
	return it.Type == harness.ItemUser && strings.HasPrefix(it.Text, NoteMark)
}

// MaxItems bounds the items a State holds. Beyond it the oldest are
// dropped, a tenth at a time, and counted in Omitted; the item log of the
// host keeps them on disk.
const MaxItems = 5000

// State is what a view draws: the conversation as the host knows it after
// the event Seq.
type State struct {
	ID      string              `json:"id"`
	Seq     uint64              `json:"seq"`
	Status  Status              `json:"status"`
	Title   string              `json:"title,omitempty"`
	Harness harness.Name        `json:"harness"`
	Session harness.SessionInfo `json:"session"`
	// Turn is the id of the running turn, "" when none runs.
	Turn string `json:"turn,omitempty"`
	// Items holds the latest snapshot of every item, in the order they
	// were first seen, deltas folded in. The first History of them come
	// from the item log of earlier runs of the conversation (a resume).
	Items   []harness.Item `json:"items,omitempty"`
	History int            `json:"history,omitempty"`
	// Omitted counts the items dropped from the front of Items (MaxItems).
	Omitted  int               `json:"omitted,omitempty"`
	Requests []harness.Request `json:"requests,omitempty"`
	Queue    []Queued          `json:"queue,omitempty"`
	Usage    *harness.Usage    `json:"usage,omitempty"`
	// Segments lists the harness sessions of the conversation in order,
	// the first included, at most MaxSegments of the latest.
	Segments []Segment `json:"segments,omitempty"`
	// MCPFailed is the text of the last NoticeMCPFailed of the harness
	// session the conversation runs on, "" while none came, cut to
	// MCPFailedMax bytes. The notice is an event, and a harness may send it
	// while it starts, before the first view subscribes; the state keeps
	// it, so that a view that subscribes later still tells it. A new
	// segment clears it: the devtools tools of the session before are gone
	// with it.
	MCPFailed string `json:"mcp_failed,omitempty"`
	// Limit is the account's usage limit as the harness session the
	// conversation runs on last reported it (harness.Limit), nil while it
	// reported none. A turn that fails for the limit (harness.ErrLimit)
	// marks it reached, with the reset an earlier report told, if any;
	// a turn that ends ok marks it no longer reached, since a failure
	// that told no reset would otherwise stay reached for good, and a 429
	// may pass long before the reset told. The state keeps it, as it keeps the usage, so that a view that
	// subscribes later tells it too; a view takes one whose reset has
	// passed as gone (harness.Limit.Expired), since no harness says so by
	// itself. A new segment clears it: the limit was the outgoing
	// harness's.
	Limit *harness.Limit `json:"limit,omitempty"`
	// Stall is the host's warning that stands about the turn that runs: a
	// harness that has sent nothing for long (harness.NoticeStalled), or
	// one that has retried for long (harness.NoticeRetryStalled); nil while
	// none stands. A harness.NoticeStallCleared and a new segment clear it.
	// The state keeps it so that a view that subscribes during the stall
	// tells it too.
	Stall *harness.Notice `json:"stall,omitempty"`
	// Cut holds the ids of the items Items holds cut to fit the wire, as
	// a remote view got them (StateReply.Cut of internal/ai/wire, and the
	// events marked Truncated: NoteCut); Conversation.Item reads them
	// whole. It is the view's own and never on the wire: the reply of
	// ai.state carries it beside the state. nil for a local view, whose
	// items are whole.
	Cut map[string]bool `json:"-"`

	index map[string]int // item id -> position in Items; nil until needed
}

// Clone returns a copy of s that shares nothing that Apply changes.
func (s *State) Clone() State {
	c := *s
	c.Items = slices.Clone(s.Items)
	c.Requests = slices.Clone(s.Requests)
	c.Queue = slices.Clone(s.Queue)
	c.Segments = slices.Clone(s.Segments)
	if s.Usage != nil {
		u := *s.Usage
		c.Usage = &u
	}
	if s.Limit != nil {
		l := *s.Limit
		c.Limit = &l
	}
	if s.Stall != nil {
		n := *s.Stall
		c.Stall = &n
	}
	if s.Cut != nil {
		c.Cut = maps.Clone(s.Cut)
	}
	c.index = nil
	return c
}

// NoteCut folds into Cut what ev says of the item it carries: an item
// snapshot marked Truncated is held cut, one that is not is whole again,
// and a delta marked Truncated leaves its item cut, whatever it was
// before. Every other event leaves Cut as it is.
func (s *State) NoteCut(ev Event) {
	if ev.Kind != KindHarness || ev.Harness == nil {
		return
	}
	id := ""
	switch {
	case ev.Harness.Item != nil:
		id = ev.Harness.Item.ID
		if !ev.Truncated {
			delete(s.Cut, id)
			return
		}
	case ev.Harness.Delta != nil && ev.Truncated:
		id = ev.Harness.Delta.Item
	default:
		return
	}
	if s.Cut == nil {
		s.Cut = map[string]bool{}
	}
	s.Cut[id] = true
}

// Find returns the item with this id.
func (s *State) Find(id string) (harness.Item, bool) {
	i, ok := s.lookup(id)
	if !ok {
		return harness.Item{}, false
	}
	return s.Items[i], true
}

func (s *State) lookup(id string) (int, bool) {
	if s.index == nil {
		s.reindex()
	}
	i, ok := s.index[id]
	return i, ok
}

func (s *State) reindex() {
	s.index = make(map[string]int, len(s.Items))
	for i, it := range s.Items {
		s.index[it.ID] = i
	}
}

// Put puts an item snapshot in: it replaces the item with the same id, or
// is appended.
func (s *State) Put(it harness.Item) {
	if i, ok := s.lookup(it.ID); ok {
		s.Items[i] = it
		return
	}
	s.Items = append(s.Items, it)
	s.index[it.ID] = len(s.Items) - 1
	if len(s.Items) > MaxItems {
		drop := MaxItems / 10
		s.Items = slices.Delete(s.Items, 0, drop)
		s.Omitted += drop
		s.History = max(0, s.History-drop)
		s.reindex()
	}
}

// AddSegment folds in the start of a harness session: it appends seg,
// dropping the oldest beyond MaxSegments, and makes seg's harness the
// conversation's. What belonged to the harness session before goes with
// it: its running turn, its requests, which nobody can answer any more,
// its usage, whose context window is not the new one's, its usage limit,
// the failure of its devtools tools and a stall the host warned of. A
// restarted segment (Segment.Restarted) runs the same harness again, and
// keeps the usage and the limit.
func (s *State) AddSegment(seg Segment) {
	s.Segments = append(s.Segments, seg)
	if n := len(s.Segments) - MaxSegments; n > 0 {
		s.Segments = slices.Delete(s.Segments, 0, n)
	}
	s.Harness = seg.Harness
	s.Turn = ""
	s.Requests = nil
	if !seg.Restarted {
		s.Usage = nil
		s.Limit = nil
	}
	s.MCPFailed = ""
	s.Stall = nil
}

// Apply folds an event of the harness into s. Status, the title and the
// queue are the host's and are not changed here. The first Session event
// that names a model gives it to the last segment, the session's own when
// it is of the same harness: a segment begins with the model asked for,
// "" or an alias, and the harness reports the model it resolved later,
// which the divider then names. A later model, set with /model, is the
// session's alone (Segment.Reported). A Limit event replaces the limit,
// a turn that failed for it marks it reached and a turn that ended ok
// marks it no longer reached (State.Limit). The
// host's notices of a stall set and clear State.Stall.
func (s *State) Apply(ev harness.Event) {
	switch {
	case ev.Session != nil:
		s.Session = *ev.Session
		if n := len(s.Segments); n > 0 && ev.Session.Model != "" && s.Segments[n-1].Harness == ev.Session.Harness && !s.Segments[n-1].Reported {
			s.Segments[n-1].Model, s.Segments[n-1].Reported = ev.Session.Model, true
		}
	case ev.Turn != nil:
		if ev.Turn.Phase == harness.TurnStarted {
			s.Turn = ev.Turn.ID
		} else if s.Turn == ev.Turn.ID || ev.Turn.ID == "" {
			s.Turn = ""
		}
		if ev.Turn.Status == harness.TurnFailed && ev.Turn.Class == harness.ErrLimit {
			// The reset an earlier report told still holds, unless it
			// passed before the turn ended: that was the window before.
			l := harness.Limit{}
			if s.Limit != nil && !s.Limit.Expired(ev.At) {
				l = *s.Limit
			}
			l.Reached = true
			s.Limit = &l
		}
		if ev.Turn.Status == harness.TurnOK && s.Limit != nil && s.Limit.Reached {
			// The turn ran, so the limit holds nothing back, whatever
			// marked it reached. What is left goes when it tells nothing.
			l := *s.Limit
			l.Reached = false
			s.Limit = &l
			if l == (harness.Limit{}) {
				s.Limit = nil
			}
		}
	case ev.Item != nil:
		s.Put(*ev.Item)
	case ev.Delta != nil:
		i, ok := s.lookup(ev.Delta.Item)
		if !ok {
			return // a delta of an item the harness never announced
		}
		switch ev.Delta.Field {
		case harness.FieldText, harness.FieldThinking:
			s.Items[i].Text += ev.Delta.Text
		case harness.FieldOutput:
			s.Items[i].Output += ev.Delta.Text
		}
	case ev.Request != nil:
		s.Requests = slices.DeleteFunc(s.Requests, func(r harness.Request) bool { return r.ID == ev.Request.ID })
		s.Requests = append(s.Requests, *ev.Request)
	case ev.Resolved != nil:
		s.Requests = slices.DeleteFunc(s.Requests, func(r harness.Request) bool { return r.ID == ev.Resolved.ID })
	case ev.Usage != nil:
		u := *ev.Usage
		s.Usage = &u
	case ev.Limit != nil:
		l := *ev.Limit
		s.Limit = &l
	case ev.Notice != nil && ev.Notice.Code == harness.NoticeMCPFailed:
		s.MCPFailed = CutText(ev.Notice.Text, MCPFailedMax)
	case ev.Notice != nil && (ev.Notice.Code == harness.NoticeStalled || ev.Notice.Code == harness.NoticeRetryStalled):
		n := *ev.Notice
		s.Stall = &n
	case ev.Notice != nil && ev.Notice.Code == harness.NoticeStallCleared:
		s.Stall = nil
	}
}

// QueueSize is the number of events a Sub holds before it tells its
// reader to resync. A view drains its queue every frame; a thousand events
// are a few seconds of the fastest stream seen in P0.
const QueueSize = 1024

// Sub is the bounded queue of one subscriber. The host pushes and never
// blocks; the subscriber reads with Next. When a push finds the queue
// full, everything queued is dropped and the next Next returns one event
// of KindResync, after which the queue fills again. It is safe for
// concurrent use.
type Sub struct {
	mu     sync.Mutex
	buf    []Event
	size   int
	resync bool
	ended  bool          // the host will push nothing more
	closed bool          // the subscriber closed it
	wake   chan struct{} // capacity 1: something changed
	cancel func()        // tells the host to forget the Sub; may be nil
}

// NewSub returns a Sub holding at most size events (QueueSize when size is
// not positive). cancel, which may be nil, is called once when the
// subscriber closes the Sub, so the host stops pushing to it.
func NewSub(size int, cancel func()) *Sub {
	if size <= 0 {
		size = QueueSize
	}
	return &Sub{size: size, wake: make(chan struct{}, 1), cancel: cancel}
}

// Push queues ev. It never blocks. A full queue is emptied and armed to
// resync. Push after End or Close does nothing. It reports whether ev was
// queued.
func (s *Sub) Push(ev Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || s.closed {
		return false
	}
	if len(s.buf) >= s.size {
		s.buf = s.buf[:0]
		s.resync = true
		s.poke()
		return false
	}
	s.buf = append(s.buf, ev)
	s.poke()
	return true
}

func (s *Sub) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// End tells the subscriber that no event follows: Next returns what is
// queued and then io.EOF. It is the host's side of the end.
func (s *Sub) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	s.poke()
}

// Close is the subscriber's side: it drops what is queued, makes Next
// return io.EOF, and tells the host to forget the Sub. A second Close does
// nothing.
func (s *Sub) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.buf = nil
	cancel := s.cancel
	s.poke()
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Next returns the next event, waiting for one until ctx ends. After the
// queue overflowed it returns one event of KindResync first. Once the Sub
// is ended and drained, or closed, it returns io.EOF.
func (s *Sub) Next(ctx context.Context) (Event, error) {
	for {
		s.mu.Lock()
		switch {
		case s.closed:
			s.mu.Unlock()
			return Event{}, io.EOF
		case s.resync:
			s.resync = false
			s.mu.Unlock()
			return Event{Kind: KindResync}, nil
		case len(s.buf) > 0:
			ev := s.buf[0]
			s.buf[0] = Event{}
			s.buf = s.buf[1:]
			s.mu.Unlock()
			return ev, nil
		case s.ended:
			s.mu.Unlock()
			return Event{}, io.EOF
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-ctx.Done():
			return Event{}, ctx.Err()
		}
	}
}

// Len returns the number of events queued.
func (s *Sub) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buf)
}

// Fit returns it cut so that its JSON encoding takes at most limit bytes,
// and whether anything was cut. It cuts the longest text field first
// (the text, the output, the input or result of a tool, an error, a
// command, a query, a diff, the path of an image, or the name, id, model
// or last step of a subagent: Item.Agent and Item.Run, which the harness
// fills from what the agent's call said), at a UTF-8 boundary,
// and repeats until the item fits or every such field is empty. The steps
// of a plan are cut before those fields when they take more than both the
// room the fields leave and half of limit, and after them when the item
// still does not fit (fitSteps): a plan of any size fits as its first
// steps. An item that still does not fit (a limit below the size of its
// id, type and state) is returned as far as it was cut, and the caller
// checks its size. it itself is not changed.
func Fit(it harness.Item, limit int) (harness.Item, bool) {
	n := jsonLen(it)
	if n <= limit {
		return it, false
	}
	it.Files = slices.Clone(it.Files)
	it.ImagePaths = slices.Clone(it.ImagePaths)
	if len(it.Steps) > 0 {
		other := it
		other.Steps = nil
		base := jsonLen(other)
		if room := base + max(limit-base, limit/2); n > room {
			it.Steps = fitSteps(it, room)
			n = jsonLen(it)
		}
	}
	for n > limit {
		fields := []*string{&it.Text, &it.Output, &it.Input, &it.Result, &it.Err, &it.Command, &it.Query,
			&it.Agent, &it.Run.ID, &it.Run.Model, &it.Run.Last}
		for i := range it.Files {
			fields = append(fields, &it.Files[i].Diff)
		}
		for i := range it.ImagePaths {
			fields = append(fields, &it.ImagePaths[i])
		}
		longest := fields[0]
		for _, f := range fields[1:] {
			if len(*f) > len(*longest) {
				longest = f
			}
		}
		if len(*longest) == 0 {
			break
		}
		// JSON may spell a byte in up to six; cutting the excess in bytes
		// is often enough, and the loop cuts again when it is not. Every
		// round makes the longest field shorter, so the loop ends.
		keep := min(len(*longest)-(n-limit)-16, len(*longest)-1)
		*longest = cutUTF8(*longest, max(keep, 0))
		n = jsonLen(it)
	}
	if n > limit && len(it.Steps) > 0 {
		it.Steps = fitSteps(it, limit)
	}
	return it, true
}

// stepFloor is the length, in bytes, below which fitSteps does not cut the
// text or the active form of a step: a step cut shorter says nothing, so a
// plan that still does not fit loses its last steps instead.
const stepFloor = 80

// minStepLen is the fewest bytes a step takes in a plan's JSON, the comma
// before it included: {"text":"","status":""}.
const minStepLen = 24

// fitSteps returns the steps of it cut so that it fits limit, its other
// fields as they are. A plan keeps at most as many first steps as the room
// its other fields leave holds steps of minStepLen bytes. The text and
// active form of every step are then cut to the longest common length that
// fits, at a UTF-8 boundary and not below stepFloor; the bytes a cut takes
// off the JSON are at least those it takes off the strings, so one round
// is mostly enough, and each round shortens the longest string. Last,
// steps are dropped from the end until the item fits or none is left. The
// steps of it are not changed; the cost is a few encodings of a plan of
// at most limit/minStepLen steps. The caller has found that it does not
// fit.
func fitSteps(it harness.Item, limit int) []harness.Step {
	other := it
	other.Steps = nil
	room := max(limit-jsonLen(other), 0)
	steps := slices.Clone(it.Steps[:min(len(it.Steps), room/minStepLen)])
	it.Steps = steps
	n := jsonLen(it)
	for n > limit {
		var total, longest int
		for _, s := range steps {
			total += len(s.Text) + len(s.Active)
			longest = max(longest, len(s.Text), len(s.Active))
		}
		if longest <= stepFloor {
			break
		}
		c := commonCut(steps, total-(n-limit)-16)
		c = min(max(c, stepFloor), longest-1)
		for i := range steps {
			steps[i].Text = cutUTF8(steps[i].Text, c)
			steps[i].Active = cutUTF8(steps[i].Active, c)
		}
		n = jsonLen(it)
	}
	for n > limit && len(steps) > 0 {
		last := steps[len(steps)-1]
		steps = steps[:len(steps)-1]
		n -= jsonLen(last) + 1 // the step and its comma
		if len(steps) == 0 {
			it.Steps = nil
			n = jsonLen(it)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return steps
}

// commonCut returns the greatest length c for which the texts and active
// forms of steps, each cut to c bytes, take at most target bytes in all,
// and 0 when none does.
func commonCut(steps []harness.Step, target int) int {
	cut := func(c int) int {
		sum := 0
		for _, s := range steps {
			sum += min(len(s.Text), c) + min(len(s.Active), c)
		}
		return sum
	}
	lo, hi := 0, 0
	for _, s := range steps {
		hi = max(hi, len(s.Text), len(s.Active))
	}
	if target < 0 {
		return 0
	}
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if cut(mid) <= target {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// CutText returns s cut to at most n bytes at a UTF-8 boundary.
func CutText(s string, n int) string { return cutUTF8(s, n) }

func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func jsonLen(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// Drop folds in the cut a host made of the conversation: the items of
// drop leave Items, the others keep their order, and of the segments
// the first segs stay, each at the first item of its own that stayed
// (or where its items were); what belonged to the harness session goes
// as Rewind lets it go. An item drop does not name stays, so that the
// items the host shows and never logs are kept.
func (s *State) Drop(drop map[string]bool, segs int) {
	before := make([]int, len(s.Items)+1) // items kept before each index
	out := make([]harness.Item, 0, len(s.Items))
	history := 0
	for i, it := range s.Items {
		before[i] = len(out)
		if drop[it.ID] {
			continue
		}
		out = append(out, it)
		if i < s.History {
			history++
		}
	}
	before[len(s.Items)] = len(out)
	s.Items, s.History = out, history
	s.reindex()
	s.Segments = s.Segments[:max(0, min(segs, len(s.Segments)))]
	for i := range s.Segments {
		if at := s.Segments[i].AtItem - s.Omitted; at >= 0 {
			s.Segments[i].AtItem = s.Omitted + before[min(at, len(before)-1)]
		}
	}
	s.Turn = ""
	s.Requests = nil
	s.Queue = nil
	s.Usage = nil
}

// Rewind folds in a rewind before the item of the id item, as near as an
// event can: the item and every item after it leave Items, the segments
// that began past the items left leave Segments, and what belonged to
// the harness session goes as AddSegment lets it go, since a new session
// follows (its segment comes as an event of its own). An item State does
// not hold, one it dropped from the front (Omitted), takes every item it
// holds. The host's cut may leave out more, or keep an item of a kept
// turn that came later (host/rewind.go), so a view takes the snapshot
// again after a rewind: the host's state, which Drop cut as the log was
// cut, holds the cut exactly.
func (s *State) Rewind(item string) {
	i, ok := s.lookup(item)
	if !ok {
		i = 0
	}
	clear(s.Items[i:])
	s.Items = s.Items[:i]
	s.History = min(s.History, i)
	s.reindex()
	at := s.Omitted + i
	s.Segments = slices.DeleteFunc(s.Segments, func(seg Segment) bool { return seg.AtItem >= at })
	s.Turn = ""
	s.Requests = nil
	s.Queue = nil
	s.Usage = nil
}
