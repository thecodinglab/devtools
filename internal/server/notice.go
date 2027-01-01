package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"devtools/internal/agent"
	"devtools/internal/agent/resume"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/server/persist"
	"devtools/internal/session"
)

// What a user who is away is told (capability ai-notices; docs/
// mobile-plan.md, section 7; docs/mobile-protocol.md, section 9). The hosts
// of devtools ai report each question, failure and finished turn with
// ai.notice; for a Claude Code or Codex started without devtools ai the
// server makes the notice itself, from the change its tracker sees
// (AgentEvent). This file decides which of them are told and when; push.go
// has them sent, by a program, since the server knows neither the devices
// nor the text nor Apple's service.
//
// A notice is told once. Its id is remembered on disk, so that neither a
// host that connects again nor a server that starts again tells it twice,
// and what is still to be decided or sent is on disk with it, so that a
// stop in between loses nothing. A notice then goes through these steps:
//
//  1. An id seen before is dropped, and so is one that a host repeats and
//     that is older than noticeStale.
//  2. proto.PushWanted, the file in which devtools phone says what the
//     paired devices want, drops what nobody wants (wanted). Without the
//     file nothing is told and no program is run.
//  3. If a window of this server had input within deskRecent, the user is
//     probably at the machine: the notice waits deskWait and is told only
//     if it still holds then (holds). That a window shows the pane plays no
//     part: it still does when the user walks away.
//  4. The program is run (push.go). It asks the host once more.
//
// Everything runs on the loop but the reading and the writing of files.

// The times of the rules. Variables for the tests.
var (
	deskRecent  = 2 * time.Minute
	deskWait    = 60 * time.Second
	noticeStale = 10 * time.Minute
)

const (
	// maxOpenNotices bounds the notices that are not decided or not sent
	// yet; the oldest is given up for one more. Each is one conversation
	// that asks or ended within the last minutes.
	maxOpenNotices = 256
	// maxNoticeConvs bounds the conversations whose last notices are known;
	// the one longest without a notice goes for one more.
	maxNoticeConvs = 512
	// noticesFileName is the file in the state directory.
	noticesFileName = "notices.json"
	// maxNoticesFile bounds what is read of it: MaxNoticesKept ids of
	// MaxNoticeID and maxOpenNotices of at most 8 KiB (proto.MaxAIHostRecord).
	maxNoticesFile = 4 << 20
)

// notice is one thing to tell, from the report to the end of its program.
// The exported fields are what the file keeps.
type notice struct {
	Event        string `json:"event"` // proto.NoticeQuestion, NoticeFailed, NoticeDone
	Notice       string `json:"notice"`
	Conversation string `json:"conversation,omitempty"` // "" for an agent known by its pane
	Turn         string `json:"turn,omitempty"`
	Pane         string `json:"pane,omitempty"` // of an agent without a conversation
	Agent        string `json:"agent"`
	Title        string `json:"title"`
	Cwd          string `json:"cwd"`
	At           int64  `json:"at"`
	Spawned      bool   `json:"spawned,omitempty"`
	Due          int64  `json:"due,omitempty"` // unix ms of the end of its wait; 0: it did not have to wait

	seq uint64 // the order of the reports
}

// subject is who the notice is about: a conversation, or the agent of a
// pane.
func (n *notice) subject() string { return subjectOf(n.Conversation, n.Pane) }

func subjectOf(conv, pane string) string {
	if conv != "" {
		return conv
	}
	return "pane " + pane
}

// lastNotices is the last question and the last turn a subject reported,
// with their places in the order of all reports.
type lastNotices struct {
	question, turn       string
	questionSeq, turnSeq uint64
}

// notices is the state of this file, owned by the loop.
type notices struct {
	ids   []string // the ids seen, the oldest first, at most proto.MaxNoticesKept
	known map[string]bool
	open  []*notice // reported and not finished, the oldest first
	last  map[string]*lastNotices
	seq   uint64

	desk time.Time // the last input of a window of this server (atDesk)

	awake      time.Time // the machine is kept awake until then (sleep.go)
	awakeArmed bool

	reading bool               // proto.PushWanted is being read
	readers []func(pushWanted) // what waits for it, in order
	badFile string             // the last error of reading it, logged once
}

// noticesFile is the form of notices.json. Boot tells whether the panes it
// names are still the ones they were: a live upgrade keeps it.
type noticesFile struct {
	Boot  string    `json:"boot"`
	IDs   []string  `json:"ids"`
	Open  []*notice `json:"open,omitempty"`
	Awake int64     `json:"awake,omitempty"` // unix ms
}

// canTell reports whether the server announces ai-notices: it has a way to
// have a push sent and a directory for what it remembers.
func (c *core) canTell() bool { return c.s.o.Push != nil && c.s.o.StateDir != "" }

// aiNotice answers ai.notice.
func (c *core) aiNotice(cn *conn, m proto.Msg) (any, *model.Error) {
	var q proto.AIHostNotice
	if err := decode(m, &q); err != nil {
		return nil, err
	}
	switch {
	case cn.remote:
		return nil, invalid("ai.notice is taken only from a program of this machine, not over a bridge")
	case cn.kind != proto.KindOneshot:
		return nil, invalid("ai.notice is taken only on a one-shot connection")
	}
	if err := q.Check(); err != nil {
		return nil, invalid(err.Error())
	}
	if !(resume.AI{}).Valid(q.Conversation) {
		return nil, invalid("conversation " + session.Sanitize(q.Conversation, 64) + " is not the id of a conversation of devtools ai")
	}
	if cn.aiHost != "" && cn.aiHost != q.Conversation {
		return nil, invalid("this connection registered conversation " + cn.aiHost + "; it reports no other")
	}
	if !c.canTell() {
		return nil, &model.Error{Code: proto.CodeUnsupported, Text: "this server sends no notifications"}
	}
	known := !c.report(&notice{
		Event: q.Event, Notice: q.Notice, Conversation: q.Conversation, Turn: q.Turn,
		Agent: proto.AgentAI, Title: session.Sanitize(q.Title, session.MaxTitle), Cwd: q.Cwd, At: q.At, Spawned: q.Spawned,
	}, q.Again)
	return proto.AIHostNoticeResult{Known: known}, nil
}

// AgentEvent is the notice of an agent of a pane that has no host to report
// it: Claude Code or Codex started without devtools ai. A turn that failed
// looks to the tracker like one that ended well.
func (c *core) AgentEvent(a proto.Agent, ev agent.Event) {
	if !c.canTell() || (a.Kind != proto.AgentClaude && a.Kind != proto.AgentCodex) {
		return
	}
	event := proto.NoticeQuestion
	if ev == agent.EventFinished {
		event = proto.NoticeDone
	}
	sum := sha256.Sum256([]byte(c.s.boot + "\x00" + a.Pane + "\x00" + strconv.FormatInt(a.Since, 10)))
	c.report(&notice{
		Event: event, Notice: "p-" + hex.EncodeToString(sum[:])[:32], Pane: a.Pane,
		Agent: a.Kind, Title: session.Sanitize(a.Title, session.MaxTitle), Cwd: a.Cwd, At: a.Since,
	}, false)
}

// report takes a notice in; false when its id was seen before. again: the
// host reports it a further time.
func (c *core) report(n *notice, again bool) bool {
	t := &c.notices
	if t.known[n.Notice] {
		return false
	}
	c.remember(n.Notice)
	c.place(n)
	if again && time.Since(time.UnixMilli(n.At)) > noticeStale {
		c.saveNotices()
		return true
	}
	t.open = append(t.open, n)
	if len(t.open) > maxOpenNotices {
		c.s.log.Warn("too many notices wait to be told; the oldest is given up", "notice", t.open[0].Notice)
		t.open = slices.Delete(t.open, 0, 1)
	}
	c.saveNotices()
	c.decide(n)
	return true
}

// remember keeps the id of a notice, in place of the oldest when there are
// too many.
func (c *core) remember(id string) {
	t := &c.notices
	if t.known == nil {
		t.known = map[string]bool{}
	}
	if len(t.ids) >= proto.MaxNoticesKept {
		delete(t.known, t.ids[0])
		t.ids = slices.Delete(t.ids, 0, 1)
	}
	t.ids = append(t.ids, id)
	t.known[id] = true
}

// place gives the notice its place in the order of the reports and makes it
// the last of its subject.
func (c *core) place(n *notice) {
	t := &c.notices
	t.seq++
	n.seq = t.seq
	if t.last == nil {
		t.last = map[string]*lastNotices{}
	}
	l := t.last[n.subject()]
	if l == nil {
		if len(t.last) >= maxNoticeConvs {
			oldest, at := "", uint64(0)
			for s, x := range t.last {
				if seq := max(x.questionSeq, x.turnSeq); oldest == "" || seq < at {
					oldest, at = s, seq
				}
			}
			delete(t.last, oldest)
		}
		l = &lastNotices{}
		t.last[n.subject()] = l
	}
	if n.Event == proto.NoticeQuestion {
		l.question, l.questionSeq = n.Notice, n.seq
	} else {
		l.turn, l.turnSeq = n.Notice, n.seq
	}
}

// isOpen reports whether the notice is not finished or given up.
func (c *core) isOpen(n *notice) bool { return slices.Contains(c.notices.open, n) }

// finish ends a notice: it was told, or it is not to be.
func (c *core) finish(n *notice) {
	t := &c.notices
	if i := slices.Index(t.open, n); i >= 0 {
		t.open = slices.Delete(t.open, i, i+1)
		c.saveNotices()
	}
}

// decide is steps 2 to 4 of a notice, first when it was reported and again
// when its wait is over.
func (c *core) decide(n *notice) {
	c.withWanted(func(w pushWanted) {
		if !c.isOpen(n) {
			return
		}
		waited := n.Due != 0
		switch {
		case !w.wants(n), waited && !c.holds(n):
			c.finish(n)
		case !waited && time.Since(c.notices.desk) < deskRecent:
			n.Due = time.Now().Add(deskWait).UnixMilli()
			c.saveNotices()
			c.wait(n)
		default:
			c.push(&pushItem{subject: n.subject(), kind: proto.PushNotice, notice: n})
		}
	})
}

// wait decides about n again once its wait is over.
func (c *core) wait(n *notice) {
	c.after(max(time.Until(time.UnixMilli(n.Due)), 0), func(c *core) { c.decide(n) })
}

// holds reports whether a notice that waited is still worth telling: a
// question while no turn ended after it and the agent waits, the end of a
// turn while it is the last thing that happened and no other turn runs. An
// agent whose status is not known counts as standing where the notice left
// it; the program that sends asks its host.
func (c *core) holds(n *notice) bool {
	status, since := "", int64(0)
	if v, ok := c.statuses()[n.subject()]; ok {
		status, since = v.status, v.since
	} else if n.Conversation == "" {
		return false // the agent of the pane ended
	}
	l := c.notices.last[n.subject()]
	if n.Event == proto.NoticeQuestion {
		if l != nil && l.turnSeq > n.seq || n.Conversation == "" && since != n.At {
			return false
		}
		return status == proto.StatusBlocked || status == "" || status == proto.Unknown
	}
	if l != nil && (l.turn != n.Notice || l.questionSeq > n.seq) {
		return false
	}
	return status != proto.StatusWorking && status != proto.StatusBlocked
}

// atDesk notes the last input of the window of cn: somebody is at this
// machine, or at one whose window shows it. A phone is not a window, also
// while it has the size of a session (fit.go).
func (c *core) atDesk(cn *conn) {
	if !cn.visitor && cn.active.After(c.notices.desk) {
		c.notices.desk = cn.active
	}
}

// --- what the devices want ---

// pushWanted is proto.PushWanted as the rules ask it.
type pushWanted struct{ proto.PushWanted }

// wants reports whether some device is to be told of the notice. A done is
// told for a conversation that is followed, and never for one another
// conversation spawned, whose parent reads the result; so never for an
// agent without a conversation. A question and a failure also go to the
// live activity of the conversation.
func (w pushWanted) wants(n *notice) bool {
	if n.Event == proto.NoticeDone {
		return w.Notify && !n.Spawned && n.Conversation != "" && slices.Contains(w.Follow, n.Conversation)
	}
	return w.Notify || w.activity(n.Conversation)
}

// activity reports whether the conversation has a live activity.
func (w pushWanted) activity(conv string) bool {
	return conv != "" && slices.Contains(w.Activities, conv)
}

// withWanted reads what the devices want, off the loop, and hands it to f on
// the loop. Every caller gets the file as it is after its call, and they are
// called in their order.
func (c *core) withWanted(f func(pushWanted)) {
	c.notices.readers = append(c.notices.readers, f)
	c.readWanted()
}

// readWanted reads the file for everybody who waits for it, unless a read
// runs: then the next one follows it.
func (c *core) readWanted() {
	t := &c.notices
	if t.reading || len(t.readers) == 0 {
		return
	}
	t.reading = true
	readers := t.readers
	t.readers = nil
	s, path := c.s, filepath.Join(c.s.o.StateDir, proto.PhoneDirName, proto.PushWantedName)
	go func() {
		w, err := readWanted(path)
		s.postSoon(func(c *core) {
			t.reading = false
			text := ""
			if err != nil {
				text = err.Error()
			}
			if text != "" && text != t.badFile {
				c.s.log.Warn("what the paired devices want to be told cannot be read; nothing is told", "file", path, "err", text)
			}
			t.badFile = text
			for _, f := range readers {
				f(pushWanted{w})
			}
			c.readWanted()
		})
	}()
}

// readWanted reads the file; a missing one wants nothing.
func readWanted(path string) (w proto.PushWanted, err error) {
	b, err := readBounded(path, proto.MaxPushWanted)
	if errors.Is(err, os.ErrNotExist) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return proto.PushWanted{}, err
	}
	return w, nil
}

// readBounded reads the file at path, an error when it is longer than max
// bytes.
func readBounded(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, errors.New("the file is longer than " + strconv.Itoa(max) + " bytes")
	}
	return b, nil
}

// --- notices.json ---

// noticesFile is the file's content now, nil when there is none to write.
func (c *core) noticesFile() []byte {
	t := &c.notices
	if c.s.o.StateDir == "" || len(t.ids) == 0 {
		return nil
	}
	f := noticesFile{Boot: c.s.boot, IDs: t.ids, Open: t.open}
	if t.awake.After(time.Now()) {
		f.Awake = t.awake.UnixMilli()
	}
	b, err := json.Marshal(f)
	if err != nil {
		panic("server: encode the notices: " + err.Error()) // strings and numbers only: never
	}
	return append(b, '\n')
}

// saveNotices hands the file to the saver, in place of an older content it
// has not started on.
func (c *core) saveNotices() {
	b := c.noticesFile()
	if b == nil || c.final {
		return
	}
	select {
	case <-c.s.told:
	default:
	}
	c.s.told <- b
}

// writeNotices writes the file; s.saveMu is held.
func (s *Server) writeNotices(b []byte) {
	if b == nil || s.o.StateDir == "" {
		return
	}
	path := filepath.Join(s.o.StateDir, noticesFileName)
	if err := persist.WriteFile(path, b); err != nil {
		s.log.Error("saving the notices failed", "file", path, "err", err.Error())
	}
}

// loadNotices reads the file as the server starts or takes over. One that
// cannot be read is logged and as good as missing: what it held is told
// again at worst.
func (c *core) loadNotices() {
	if c.s.o.StateDir == "" {
		return
	}
	path := filepath.Join(c.s.o.StateDir, noticesFileName)
	b, err := readBounded(path, maxNoticesFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f noticesFile
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		c.s.log.Warn("the notices of the last server cannot be read", "file", path, "err", err.Error())
		return
	}
	for _, id := range f.IDs {
		if id != "" && !c.notices.known[id] {
			c.remember(id)
		}
	}
	// A clock that went back does not keep the machine awake for longer.
	c.notices.awake = time.UnixMilli(min(f.Awake, time.Now().Add(pushAwake).UnixMilli()))
	for _, n := range f.Open {
		stale := time.Since(time.UnixMilli(max(n.At, n.Due))) > noticeStale
		gone := n.Conversation == "" && f.Boot != c.s.boot // its pane ended with the last server
		if stale || gone || len(c.notices.open) >= maxOpenNotices {
			continue
		}
		c.place(n)
		c.notices.open = append(c.notices.open, n)
	}
}

// resumeNotices goes on with the notices that were loaded, once the loop
// runs.
func (c *core) resumeNotices() {
	if !c.canTell() {
		return
	}
	for _, n := range slices.Clone(c.notices.open) {
		if n.Due != 0 {
			c.wait(n)
		} else {
			c.decide(n)
		}
	}
}
