package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
)

// PushRunner has one push sent (docs/mobile-protocol.md, section 9). The
// server decides what is told and when; the program that is run knows the
// devices, the text and Apple's service. The production one runs the
// server's own image as `devtools phone push`, as aiSearch runs its
// program, off the loop: the job in proto.PushJobEnv, the state directory
// of devtools ai in proto.EnvAIState and that of the server in
// XDG_STATE_HOME as it was inherited, no DEVTOOLS_PANE and no credential;
// its output at most proto.MaxPushResult bytes. ctx ends after three
// minutes and when the server stops.
//
// The server calls it only while proto.PushWanted says that a device
// wants something, for one job at a time per conversation.
type PushRunner func(ctx context.Context, job proto.PushJob) (proto.PushResult, error)

// PushProgram is the PushRunner of a server with the options o, which name
// its running image (Self) and the environment it hands on.
func PushProgram(o Options) PushRunner {
	return func(ctx context.Context, job proto.PushJob) (proto.PushResult, error) {
		var res proto.PushResult
		exe, state := o.image(), aiStateDir(o)
		if exe == "" || state == "" {
			return res, errors.New("the server does not know its own program or the state directory of devtools ai")
		}
		text, ok := job.Encoded()
		if !ok {
			return res, fmt.Errorf("the job is longer than %d bytes", proto.MaxPushJob)
		}
		out, err := pushRun(ctx, exe, []string{"phone", "push"}, ownEnv(o.Env, state, proto.PushJobEnv, text), proto.MaxPushResult)
		if ctx.Err() != nil {
			return res, fmt.Errorf("devtools phone push was ended: %w", ctx.Err())
		}
		if err != nil {
			return res, err
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return proto.PushResult{}, fmt.Errorf("devtools phone push printed no result: %v", err)
		}
		return res, nil
	}
}

// pushRun runs the program; the tests replace it.
var pushRun = platform.RunCheck

// The times of the pushes. Variables for the tests.
var (
	pushTimeout = 3 * time.Minute
	pushAwake   = proto.PushAwakeMinutes * time.Minute
	// activityRefresh is how often the live activity of a conversation that
	// works on is updated: its stale date is 30 minutes ahead.
	activityRefresh = 20 * time.Minute
	// hostGone is how long the host of a conversation may be away before
	// its live activity is told: one that connects again, and the panes of
	// a server that upgraded itself, are back within it.
	hostGone = 10 * time.Second
)

const (
	// maxPushAtOnce bounds the programs that run at the same time. Each
	// waits for Apple's service most of its time.
	maxPushAtOnce = 4
	// maxPushQueue bounds the pushes that wait for their turn. Notices are
	// bounded by maxOpenNotices already, and a conversation has at most one
	// update of its activity in it.
	maxPushQueue = 2 * maxOpenNotices
)

// pushItem is one push from the decision to the end of its program.
type pushItem struct {
	subject string // notice.subject, or the conversation of an activity
	kind    string // proto.PushNotice, proto.PushActivity
	notice  *notice
	last    standing // of an activity: how the conversation stood last
}

// pushes is the state of this file, owned by the loop.
type pushes struct {
	queue   []*pushItem
	running map[string]context.CancelFunc // by subject: one at a time for each
	follows map[string]*follow            // the conversations whose status is watched for a live activity
	// absences counts the times a host was found gone (follow.gone).
	absences uint64
}

// push has one push sent as soon as a program may run for it. A newer
// update of an activity replaces one that waits.
func (c *core) push(it *pushItem) {
	q := &c.pushes
	if it.kind == proto.PushActivity {
		if i := slices.IndexFunc(q.queue, func(x *pushItem) bool { return x.kind == it.kind && x.subject == it.subject }); i >= 0 {
			q.queue[i] = it
			return
		}
	}
	if len(q.queue) >= maxPushQueue {
		c.s.log.Warn("too many pushes wait; one is given up", "kind", it.kind, "subject", it.subject)
		if it.notice != nil {
			c.finish(it.notice)
		}
		return
	}
	q.queue = append(q.queue, it)
	c.startPushes()
}

// startPushes runs the programs that may run now, the pushes of one subject
// after each other in their order.
func (c *core) startPushes() {
	q := &c.pushes
	for i := 0; i < len(q.queue) && len(q.running) < maxPushAtOnce; {
		it := q.queue[i]
		if q.running[it.subject] != nil {
			i++
			continue
		}
		q.queue = slices.Delete(q.queue, i, i+1)
		if it.notice != nil && !c.isOpen(it.notice) {
			continue // given up meanwhile
		}
		c.startPush(it)
	}
}

func (c *core) startPush(it *pushItem) {
	q, s, run, job := &c.pushes, c.s, c.s.o.Push, c.jobOf(it)
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	if q.running == nil {
		q.running = map[string]context.CancelFunc{}
	}
	q.running[it.subject] = cancel
	// As for a search, the loop is one of the server's goroutines, so the
	// group is not waited for to its end while this Add runs.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		go func() {
			select {
			case <-s.quit: // the server stops
				cancel()
			case <-ctx.Done():
			}
		}()
		res, err := run(ctx, job)
		s.post(func(c *core) {
			delete(c.pushes.running, it.subject)
			c.pushed(it, job, res, err)
			c.startPushes()
		})
	}()
}

// pushed takes the result of a program: the notice is told, whatever came
// of it, since the program has tried as long as it makes sense and keeps
// its error for push.status. After one that reached a device the machine
// stays awake, so that the user finds it.
func (c *core) pushed(it *pushItem, job proto.PushJob, res proto.PushResult, err error) {
	switch {
	case err != nil:
		c.s.log.Warn("a push failed", "kind", job.Kind, "event", job.Event, "subject", it.subject, "err", err.Error())
	case res.Error != "":
		c.s.log.Warn("a push did not reach every device", "kind", job.Kind, "event", job.Event, "subject", it.subject, "sent", res.Sent, "err", res.Error)
	default:
		c.s.log.Info("a push was sent", "kind", job.Kind, "event", job.Event, "subject", it.subject, "sent", res.Sent, "skipped", res.Skipped)
	}
	if it.notice == nil {
		return
	}
	if err == nil && res.Sent > 0 {
		c.notices.awake = time.Now().Add(pushAwake)
		c.keepAwake()
	}
	c.finish(it.notice)
}

// jobOf is the job of a push as things stand when its program starts.
func (c *core) jobOf(it *pushItem) proto.PushJob {
	all := c.statuses()
	now, known := all[it.subject]
	waits := 0
	for _, v := range all {
		if v.status == proto.StatusBlocked {
			waits++
		}
	}
	if n := it.notice; n != nil {
		job := proto.PushJob{
			Kind: it.kind, Event: n.Event, Notice: n.Notice, Conversation: n.Conversation, Turn: n.Turn, Pane: n.Pane,
			Agent: n.Agent, Title: n.Title, Cwd: n.Cwd, Status: proto.StatusDone, Since: n.At, At: n.At, Waits: waits,
		}
		if job.Pane == "" {
			job.Pane = now.pane
		}
		if n.Event == proto.NoticeQuestion {
			// The report can be ahead of the status the server knows.
			job.Status = proto.StatusBlocked
			if now.status != proto.StatusBlocked {
				job.Waits++
			}
		}
		return job
	}
	if !known {
		now = it.last
		now.status, now.pane, now.since = proto.StatusIdle, "", time.Now().UnixMilli()
	}
	if now.status == proto.Unknown {
		now.status = proto.StatusIdle
	}
	return proto.PushJob{
		Kind: it.kind, Conversation: it.subject, Pane: now.pane, Agent: proto.AgentAI, Status: now.status,
		Since: now.since, Title: now.title, Cwd: now.cwd, At: time.Now().UnixMilli(), Waits: waits,
	}
}

// --- how the agents stand ---

// standing is how an agent of this machine stands.
type standing struct {
	status     string // proto.Status*, proto.Unknown
	since      int64
	title, cwd string
	pane       string // "" outside devtools
}

// statuses is how every agent of this machine stands, by subject: a
// conversation that a host outside devtools runs and a pane shows is one.
func (c *core) statuses() map[string]standing {
	out := make(map[string]standing, len(c.known.Agents)+len(c.hosts))
	for pane, a := range c.known.Agents {
		out[subjectOf(a.Conversation, pane)] = standing{status: a.Status, since: a.Since, title: a.Title, cwd: a.Cwd, pane: pane}
	}
	for id, h := range c.hosts {
		out[id] = standing{status: h.rec.Status, since: h.rec.Since, title: h.rec.Title, cwd: h.rec.Cwd, pane: out[id].pane}
	}
	return out
}

// --- live activities ---

// follow is a conversation the server watches for a live activity. All are
// watched: only the file says which have one, and it is read when there is
// something to tell.
type follow struct {
	phase string // the status an activity shows; idle and done are one
	turn  uint64 // the number of the change that set phase
	last  standing
	gone  uint64 // 0 while the conversation has a host, else the number of the time it has none
}

// phaseOf is the status a live activity tells apart, "" for one that says
// nothing. What became of a turn that ended, the program asks the host.
func phaseOf(status string) string {
	switch status {
	case proto.StatusWorking, proto.StatusBlocked:
		return status
	case proto.StatusIdle, proto.StatusDone:
		return proto.StatusIdle
	}
	return ""
}

// followStatuses tells the live activities of the conversations whose status
// changed, after changes went into the state.
func (c *core) followStatuses(changes []proto.Change) {
	if !c.canTell() || !slices.ContainsFunc(changes, func(ch proto.Change) bool {
		return ch.Kind == proto.KindAgent || ch.Kind == proto.KindAIHost
	}) {
		return
	}
	q := &c.pushes
	if q.follows == nil {
		q.follows = map[string]*follow{}
	}
	now := map[string]standing{}
	for subject, v := range c.statuses() {
		if v.pane == "" || subject != subjectOf("", v.pane) {
			now[subject] = v
		}
	}
	for conv, v := range now {
		phase := phaseOf(v.status)
		if phase == "" {
			continue
		}
		f := q.follows[conv]
		if f == nil {
			f = &follow{phase: proto.StatusIdle}
			q.follows[conv] = f
		}
		f.last, f.gone = v, 0
		if f.phase == phase {
			continue
		}
		f.phase = phase
		f.turn++
		c.tellActivity(conv)
		if phase == proto.StatusWorking {
			c.refreshActivity(conv, f, f.turn)
		}
	}
	for conv, f := range q.follows {
		if _, ok := now[conv]; ok || f.gone != 0 {
			continue
		}
		q.absences++
		absence := q.absences
		f.gone = absence
		c.after(hostGone, func(c *core) {
			if c.pushes.follows[conv] == f && f.gone == absence {
				delete(c.pushes.follows, conv)
				c.tellGone(conv, f.last)
			}
		})
	}
}

// refreshActivity tells the activity of a conversation again while it works
// on in the same turn.
func (c *core) refreshActivity(conv string, f *follow, turn uint64) {
	c.after(activityRefresh, func(c *core) {
		if c.pushes.follows[conv] != f || f.turn != turn {
			return
		}
		if f.gone == 0 {
			c.tellActivity(conv)
		}
		c.refreshActivity(conv, f, turn)
	})
}

// tellActivity has the live activity of the conversation updated, if a
// device has one.
func (c *core) tellActivity(conv string) { c.tellGone(conv, standing{}) }

// tellGone is tellActivity for a conversation whose host ended; last is how
// it stood before.
func (c *core) tellGone(conv string, last standing) {
	c.withWanted(func(w pushWanted) {
		if w.activity(conv) {
			c.push(&pushItem{subject: conv, kind: proto.PushActivity, last: last})
		}
	})
}
