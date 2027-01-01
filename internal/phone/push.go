package phone

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"sync"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// Pushes: what the devices asked for (push.set, push.status, push.test),
// and `devtools phone push`, which the server runs for each job: it picks
// the devices, asks the host of the conversation for the text, and sends.

func bigInt(b []byte) *big.Int { return new(big.Int).SetBytes(b) }

// pushSet keeps what the device wants from this machine.
func (o *Options) pushSet(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.PushSet
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	bad := func(id string) bool { return !store.Valid(id) }
	if !q.Check() || slices.ContainsFunc(q.Follow, bad) ||
		slices.ContainsFunc(q.Activities, func(a phonewire.PushActivity) bool { return bad(a.Conversation) }) {
		return nil, nil, invalid("a token, a topic or a conversation is none, or there are too many")
	}
	var r phonewire.PushSetReply
	err := o.Dir.changePush(c.Device.ID, func(p *phonewire.PushDevice) {
		if q.Revision >= p.Set.Revision {
			p.Set, r.Applied = q, true
		}
	})
	if err != nil {
		return nil, nil, err
	}
	_, r.NotifiesNot = o.serverInfo(ctx)
	r.Notifies = r.NotifiesNot == ""
	return r, nil, nil
}

// pushStatus tells how the last pushes to the device went.
func (o *Options) pushStatus(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	ps, err := o.Dir.pushState()
	if err != nil {
		return nil, nil, err
	}
	p := ps.Devices[c.Device.ID]
	r := phonewire.PushStatusReply{Last: p.Last, LastActivity: p.LastActivity}
	_, r.NotifiesNot = o.serverInfo(ctx)
	r.Notifies = r.NotifiesNot == ""
	return r, nil, nil
}

// The pauses before each try of a push. Three tries with a request of
// apnsTimeout each end within two minutes, two within the time of
// push.test.
var (
	pushTries = []time.Duration{0, 5 * time.Second, 45 * time.Second}
	testTries = []time.Duration{0, 4 * time.Second}
)

// pushTest sends one notification to the device that asks.
func (o *Options) pushTest(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	k, err := o.pushKey()
	if err != nil {
		return nil, nil, &CallError{phonewire.CodeNoKey, err.Error()}
	}
	ps, err := o.Dir.pushState()
	if err != nil {
		return nil, nil, err
	}
	to := ps.Devices[c.Device.ID].Set.Notifications
	if to == nil {
		return nil, nil, &CallError{phonewire.CodeNoToken, "the phone gave no token for notifications"}
	}
	sign, err := o.Dir.signKey(false)
	if err != nil {
		return nil, nil, err
	}
	p := phonewire.Payload{Kind: phonewire.KindTest, Machine: machineName(), Title: "Test"}
	d, err := o.notify(ctx, k, sign, c.Device, *to, "test-"+randomID(), p, testTries)
	if err != nil {
		return nil, nil, err
	}
	return phonewire.PushTestReply{Delivery: d}, nil, nil
}

// randomID is 32 lower case hex digits of crypto/rand.
func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// notify encrypts p for the device, sends it, and keeps how it went. An
// error is one of this machine, before anything was sent.
func (o *Options) notify(ctx context.Context, k *apnsKey, sign ed25519.PrivateKey, dev phonewire.Device, to phonewire.PushTarget, notice string, p phonewire.Payload, tries []time.Duration) (phonewire.Delivery, error) {
	pub, err := ecdh.X25519().NewPublicKey(dev.PushKey)
	if err != nil {
		return phonewire.Delivery{}, fmt.Errorf("the push key of %s is none: %w", dev.Name, err)
	}
	p.Version, p.Device, p.Event, p.At = phonewire.Version, dev.ID, phonewire.EventID(notice, dev.ID), time.Now().UnixMilli()
	enc, sealed, err := phonewire.Seal(sign, pub, p.Event, p.Encode())
	if err != nil {
		return phonewire.Delivery{}, err
	}
	body, err := json.Marshal(phonewire.NewAPNsBody(p.Event, enc, sealed))
	if err != nil {
		return phonewire.Delivery{}, err
	}
	d, gone := o.deliver(ctx, k, dev, Push{Target: to, Priority: phonewire.PriorityNow, Body: body}, tries)
	return d, o.kept(o.Dir.changePush(dev.ID, func(x *phonewire.PushDevice) {
		x.Last = &d
		if gone && x.Set.Notifications != nil && x.Set.Notifications.Token == to.Token {
			x.Set.Notifications = nil // until the app says a new one
		}
	}))
}

// updateActivity sends an update of a live activity, and keeps how it went.
func (o *Options) updateActivity(ctx context.Context, k *apnsKey, dev phonewire.Device, a phonewire.PushActivity, state string, since int64, alert bool) (phonewire.Delivery, error) {
	now := time.Now().Unix()
	aps := phonewire.ActivityAPS{
		Timestamp: now, Event: phonewire.ActivityUpdate, StaleDate: now + phonewire.StaleSeconds,
		State: phonewire.ContentState{State: state, Since: since, ID: a.ID},
	}
	priority := phonewire.PriorityLater
	if state == phonewire.ActivityEnded {
		aps.Event = phonewire.ActivityEnd
	}
	if alert {
		aps.Alert = &phonewire.ActivityAlert{Title: phonewire.AlertTitle, Body: phonewire.AlertBody, Sound: "default"}
		priority = phonewire.PriorityNow
	}
	body, err := json.Marshal(phonewire.ActivityBody{APS: aps})
	if err != nil {
		return phonewire.Delivery{}, err
	}
	to := phonewire.PushTarget{Token: a.Token, Environment: a.Environment, Topic: a.Topic}
	d, gone := o.deliver(ctx, k, dev, Push{Target: to, Activity: true, Priority: priority, Body: body}, pushTries)
	return d, o.kept(o.Dir.changePush(dev.ID, func(x *phonewire.PushDevice) {
		x.LastActivity = &d
		if gone || state == phonewire.ActivityEnded && d.State == phonewire.DeliverySent {
			x.Set.Activities = slices.DeleteFunc(x.Set.Activities, func(b phonewire.PushActivity) bool { return b.Token == a.Token })
		}
	}))
}

// kept drops the error of a device that was removed while it was sent to.
func (o *Options) kept(err error) error {
	if errors.Is(err, errGone) {
		return nil
	}
	return err
}

// unasked is why a push is not to go to its device any more.
type unasked struct{ error }

// addressed reports why p is not to go to the device: it was removed, or
// the token is no longer what it asks to be told by. It is looked up before
// every request, since minutes may lie between the choice of the devices
// and the last one.
func (o *Options) addressed(dev phonewire.Device, p Push) error {
	ds, err := o.Dir.Devices()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(ds, func(v phonewire.Device) bool { return v.ID == dev.ID }) {
		return errGone
	}
	ps, err := o.Dir.pushState()
	if err != nil {
		return err
	}
	set := ps.Devices[dev.ID].Set
	if p.Activity && slices.ContainsFunc(set.Activities, func(a phonewire.PushActivity) bool { return a.Token == p.Target.Token }) ||
		!p.Activity && set.Notifications != nil && set.Notifications.Token == p.Target.Token {
		return nil
	}
	return errors.New("the phone does not ask for it any more")
}

// deliver sends p with a new apns-id, once after each of the pauses, until
// Apple answers with something a further try does not change, or the device
// is no longer to be sent it (addressed). gone says that the token is no
// longer one.
func (o *Options) deliver(ctx context.Context, k *apnsKey, dev phonewire.Device, p Push, tries []time.Duration) (d phonewire.Delivery, gone bool) {
	if o.pushTry != nil {
		tries = o.pushTry
	}
	send := o.sender(k, func(p Push) error {
		if err := o.addressed(dev, p); err != nil {
			return unasked{err}
		}
		return nil
	})
	p.ID = store.NewID()
	d.State = phonewire.DeliveryFailed
	for _, wait := range tries {
		select {
		case <-ctx.Done():
			if d.Reason == "" {
				d.Reason = "there was no time left"
			}
			return d, false
		case <-time.After(wait):
		}
		p.Expires = time.Now().Unix() + phonewire.ExpireSeconds
		status, reason, err := send(ctx, p)
		if errors.As(err, new(unasked)) {
			d.At, d.Reason = time.Now().UnixMilli(), oneLine(err.Error(), 300)
			return d, false
		}
		d.At, d.Attempts, d.Status, d.Reason = time.Now().UnixMilli(), d.Attempts+1, status, reason
		switch {
		case err != nil:
			d.Status, d.Reason = 0, oneLine(err.Error(), 300)
			continue
		case status == 200:
			d.State = phonewire.DeliverySent
			return d, false
		case status == 410, status == 400 && reason == "BadDeviceToken":
			return d, true
		case status == 429, status >= 500:
			continue
		}
		return d, false
	}
	return d, false
}

// --- devtools phone push ---

// pushTime bounds all of one job: the server ends the program after three
// minutes.
const pushTime = 150 * time.Second

// SendJob is `devtools phone push`: it sends what the job tells to every
// device that wants it, and says what came of it.
func (o *Options) SendJob(ctx context.Context, job proto.PushJob) proto.PushResult {
	ctx, cancel := context.WithTimeout(ctx, pushTime)
	defer cancel()
	res := o.sendJob(ctx, job)
	word := fmt.Sprintf("sent=%d", res.Sent)
	if res.Skipped != "" {
		word = "skipped=" + res.Skipped
	}
	o.Dir.Log("-", "push", job.Kind, job.Event, word, res.Error)
	return res
}

// wants is what one device is sent for a job.
type wants struct {
	dev    phonewire.Device
	notify *phonewire.PushTarget
	acts   []phonewire.PushActivity
}

func (o *Options) sendJob(ctx context.Context, job proto.PushJob) proto.PushResult {
	fail := func(err error) proto.PushResult { return proto.PushResult{Error: oneLine(err.Error(), 1<<10)} }
	if job.Kind != proto.PushNotice && job.Kind != proto.PushActivity || job.Conversation != "" && !store.Valid(job.Conversation) {
		return fail(errors.New("the job is none this build of devtools knows"))
	}
	ds, err := o.Dir.Devices()
	if err != nil {
		return fail(err)
	}
	ps, err := o.Dir.pushState()
	if err != nil {
		return fail(err)
	}
	var to []wants
	for _, dev := range ds {
		if w := wanted(job, dev, ps.Devices[dev.ID].Set); w.notify != nil || w.acts != nil {
			to = append(to, w)
		}
	}
	if len(to) == 0 {
		return proto.PushResult{Skipped: proto.PushSkipNoDevice}
	}
	k, err := o.pushKey()
	if errors.Is(err, errNoKey) {
		return proto.PushResult{Skipped: proto.PushSkipNoKey}
	}
	if err != nil {
		return fail(err)
	}
	t := o.ask(ctx, job)
	if t.over {
		return proto.PushResult{Skipped: proto.PushSkipAnswered}
	}
	sign, err := o.Dir.signKey(false)
	if err != nil {
		return fail(err)
	}

	// The devices do not wait for each other: one whose token is slow to
	// fail delays nobody.
	var mu sync.Mutex
	var res proto.PushResult
	var all sync.WaitGroup
	turns := make(chan struct{}, 4)
	for _, w := range to {
		all.Go(func() {
			turns <- struct{}{}
			defer func() { <-turns }()
			err := o.sendTo(ctx, k, sign, w, job, t)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				res.Sent++
			} else {
				res.Error = oneLine(w.dev.Name+": "+err.Error(), 1<<10)
			}
		})
	}
	all.Wait()
	return res
}

// wanted is what the device asked for of the job: every change for a live
// activity, and a question and a failure of its conversation too, which ring
// there whether the device takes notifications or not. A notification is for
// one that does, of a question and a failure always, and of a done, which
// rings nowhere else, only when it follows the conversation.
func wanted(job proto.PushJob, dev phonewire.Device, set phonewire.PushSet) wants {
	w := wants{dev: dev}
	for _, a := range set.Activities {
		if job.Conversation != "" && a.Conversation == job.Conversation {
			w.acts = append(w.acts, a)
		}
	}
	if job.Kind == proto.PushActivity {
		return w
	}
	if job.Event == proto.NoticeDone && (set.Notifications == nil || !slices.Contains(set.Follow, job.Conversation)) {
		w.acts = nil // the job of the activity tells it
		return w
	}
	w.notify = set.Notifications
	return w
}

// sendTo sends the job to one device. An activity tells a notice with an
// alert of its own; the notification is for when there is none, or Apple
// refused it.
func (o *Options) sendTo(ctx context.Context, k *apnsKey, sign ed25519.PrivateKey, w wants, job proto.PushJob, t told) error {
	failed := func(d phonewire.Delivery) error {
		if d.State == phonewire.DeliverySent {
			return nil
		}
		if d.Status == 0 {
			return errors.New(d.Reason)
		}
		return fmt.Errorf("Apple answered %d %s", d.Status, d.Reason)
	}
	var last error
	sent := false
	for _, a := range w.acts {
		d, err := o.updateActivity(ctx, k, w.dev, a, t.state, t.since, job.Kind == proto.PushNotice)
		if err == nil {
			err = failed(d)
		}
		if err != nil {
			last = err
		} else {
			sent = true
		}
	}
	if w.notify == nil || sent {
		if sent {
			return nil
		}
		return last
	}
	d, err := o.notify(ctx, k, sign, w.dev, *w.notify, job.Notice, t.payload, pushTries)
	if err != nil {
		return err
	}
	return failed(d)
}

// told is what a push says: the payload but for what is the device's, and
// the state of a live activity. over: there is nothing to tell any more.
type told struct {
	payload phonewire.Payload
	state   string
	since   int64 // unix s
	over    bool
}

// askTime bounds the question to a host: a push without the text is better
// than none.
const askTime = 10 * time.Second

// ask finds out what the job is about: from the host of the conversation,
// from its record once the host has gone, and without either from the job
// alone.
func (o *Options) ask(ctx context.Context, job proto.PushJob) told {
	t := told{since: job.Since / 1000, state: phonewire.ActivityWorking}
	p := &t.payload
	p.Machine, p.Kind, p.Title, p.Conversation, p.Pane, p.Waits = machineName(), job.Event, oneLine(job.Title, phonewire.MaxTitle), job.Conversation, job.Pane, job.Waits
	var d store.Dir
	var rec *store.Record
	if job.Conversation != "" {
		var err error
		if d, err = o.state(); err == nil {
			rec = recordOf(d, job.Conversation)
		}
	}
	if rec != nil && rec.Project != "" {
		p.Project, p.Worktree = rec.Project, rec.Worktree
	} else if at, err := o.worktree(job.Cwd, true); err == nil {
		p.Project, p.Worktree = at.Project, at.Worktree
	}
	switch job.Event {
	case proto.NoticeQuestion:
		t.state = phonewire.ActivityNeedsYou
	case proto.NoticeFailed:
		t.state = phonewire.ActivityFailed
	case proto.NoticeDone:
		t.state = phonewire.ActivityDone
	default:
		switch job.Status {
		case proto.StatusBlocked:
			t.state = phonewire.ActivityNeedsYou
		case proto.StatusIdle, proto.StatusDone:
			t.state = phonewire.ActivityDone
		}
	}
	if job.Conversation == "" || job.Kind == proto.PushActivity && t.state != phonewire.ActivityDone {
		return t
	}

	if _, runs := d.LiveRun(job.Conversation); !runs {
		// Nobody can answer a question of a host that has gone.
		t.over = job.Event == proto.NoticeQuestion
		if job.Kind == proto.PushActivity {
			t.state = phonewire.ActivityEnded
		} else if rec != nil && rec.LastTurn != nil && (string(rec.LastTurn.Ref) == job.Turn || slices.Contains(rec.LastTurn.Also, harness.TurnRef(job.Turn))) {
			outcome(p, rec.LastTurn.Final, rec.LastTurn.Err, rec.LastTurn.FinalTruncated)
		}
		return t
	}
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	socket, ok := d.Live(job.Conversation)
	if !ok {
		return t
	}
	c, err := wire.Dial(ctx, socket)
	if err != nil {
		return t
	}
	defer c.Close()
	w, err := c.Hello(ctx)
	if err != nil || w.Conversation != job.Conversation {
		return t
	}
	if job.Event == proto.NoticeQuestion {
		q, open, err := question(ctx, c, w, job)
		if err == nil {
			p.Question, t.over = q, !open
		}
		return t
	}
	latest, err := c.Turn(ctx, "")
	if err != nil {
		return t
	}
	if job.Kind == proto.PushActivity {
		if latest.TurnStatus == harness.TurnFailed || latest.Status == wire.TurnEnded {
			t.state = phonewire.ActivityFailed
		}
		return t
	}
	r, err := c.Turn(ctx, harness.TurnRef(job.Turn))
	if err != nil {
		return t
	}
	t.over = latest.Turn != r.Turn // the user, or another agent, went on
	outcome(p, r.FinalMessage, r.Err, r.FinalTruncated)
	return t
}

// outcome puts how a turn ended into p.
func outcome(p *phonewire.Payload, final, failure string, truncated bool) {
	if p.Kind == phonewire.KindFailed {
		p.Error = cut(failure, phonewire.MaxPayload)
		return
	}
	p.Final = cut(final, phonewire.MaxPayload)
	p.Cut = truncated || len(p.Final) < len(final)
}

// maxOptions bounds the options a push names.
const maxOptions = 8

// question asks the host for the request the job is about, which is that
// of the token in the id of the notice. ai.turn knows the first open one
// alone, so a host that names the tokens is asked for its state, with one
// item. open false: it was answered.
func question(ctx context.Context, c *wire.Client, w wire.Welcome, job proto.PushJob) (q *phonewire.PayloadQuestion, open bool, err error) {
	if slices.Contains(w.Features, wire.FeatureStateLimit) && slices.Contains(w.Features, wire.FeatureRequestToken) {
		s, err := c.StateWithin(ctx, wire.State{Limit: 1, Bytes: wire.MinStateBytes})
		if err != nil {
			return nil, false, err
		}
		for _, r := range s.State.Requests {
			if "q-"+r.Token == job.Notice {
				return ofRequest(r), true, nil
			}
		}
		return nil, false, nil
	}
	r, err := c.Turn(ctx, "")
	if err != nil || r.PendingQuestion == nil {
		return nil, false, err
	}
	x := r.PendingQuestion
	return ofRequest(harness.Request{ID: x.Request, Token: x.Token, Kind: x.Kind, Title: x.Title, Text: x.Text, Questions: x.Questions}), true, nil
}

// ofRequest is the request as a push tells it: the first of its questions,
// or the approval with its decisions.
func ofRequest(r harness.Request) *phonewire.PayloadQuestion {
	q := &phonewire.PayloadQuestion{Request: r.ID, Token: r.Token}
	if len(r.Questions) > 0 {
		first := r.Questions[0]
		q.ID, q.Text, q.Multi, q.More = first.ID, cut(first.Text, phonewire.MaxPayload), first.Multi, len(r.Questions) > 1
		for _, x := range first.Options {
			q.Options, q.Details = append(q.Options, x.Label), append(q.Details, detail(x.Description))
		}
	} else {
		q.Text = r.Title
		if r.Text != "" && r.Text != r.Title {
			if q.Text != "" {
				q.Text += "\n"
			}
			q.Text += r.Text
		}
		q.Text, q.Options = cut(q.Text, phonewire.MaxPayload), slices.Clone(r.Decisions)
		q.More = r.Schema != "" // an answer has fields the app asks for
	}
	if !slices.ContainsFunc(q.Details, func(s string) bool { return s != "" }) {
		q.Details = nil
	}
	// A label is sent whole or not at all: it is what the answer names.
	if len(q.Options) > maxOptions || slices.ContainsFunc(q.Options, func(s string) bool { return cut(s, 256) != s }) {
		q.Options, q.Details, q.More = nil, nil, true
	}
	return q
}

// maxDetail bounds what a push says of one answer, in bytes: three of them
// and a question fit beside each other.
const maxDetail = 160

// detail is what an answer means, on one line.
func detail(s string) string {
	const more = "…"
	if d := oneLine(s, maxDetail); d == oneLine(s, len(s)) {
		return d
	}
	return oneLine(s, maxDetail-len(more)) + more
}
