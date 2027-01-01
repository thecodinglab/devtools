package phone

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/config"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

func writeP8(t *testing.T, dir string) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "key.p8")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// apple is Apple's service as a Sender sees it.
type apple struct {
	mu   sync.Mutex
	got  []Push
	says func(n int, p Push) (int, string, error)
}

func (a *apple) send(_ context.Context, p Push) (int, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, p)
	if a.says == nil {
		return 200, "", nil
	}
	return a.says(len(a.got), p)
}

// pushRig is a machine that can push, with a device that takes
// notifications.
func pushRig(t *testing.T) (*rig, *apple, phonewire.Device, *appKeys) {
	r := newRig(t)
	r.withKey(t)
	a := &apple{}
	r.Sender = a.send
	r.pushTry = []time.Duration{0, 0, 0}
	dev, k := r.pair("iphone")
	return r, a, dev, k
}

func target(token string) *phonewire.PushTarget {
	return &phonewire.PushTarget{Token: token, Environment: phonewire.EnvDevelopment, Topic: "org.example.app"}
}

func (r *rig) set(dev phonewire.Device, s phonewire.PushSet) phonewire.PushSetReply {
	r.t.Helper()
	var got phonewire.PushSetReply
	if _, err := r.ask(dev, s, nil, &got); err != nil {
		r.t.Fatal(err)
	}
	return got
}

// open reads a notification as the app's extension does.
func (r *rig) open(k *appKeys, p Push) phonewire.Payload {
	r.t.Helper()
	var b phonewire.APNsBody
	if err := json.Unmarshal(p.Body, &b); err != nil || len(p.Body) > phonewire.MaxAPNsBody {
		r.t.Fatalf("the body has %d bytes, %v", len(p.Body), err)
	}
	if b.APS.Alert.Body != phonewire.AlertBody || b.APS.MutableContent != 1 {
		r.t.Errorf("the clear part is %+v", b.APS)
	}
	sign, err := r.Dir.signKey(false)
	if err != nil {
		r.t.Fatal(err)
	}
	plain, err := phonewire.Open(sign.Public().(ed25519.PublicKey), k.push, b.Event, b.Enc, b.Sealed)
	if err != nil {
		r.t.Fatal(err)
	}
	var out phonewire.Payload
	if err := json.Unmarshal(plain, &out); err != nil || out.Event != b.Event {
		r.t.Errorf("the payload is %s, %v", plain, err)
	}
	return out
}

func TestPushSetKeepsTheNewestAndTellsTheServerWhatIsWanted(t *testing.T) {
	r, _, dev, _ := pushRig(t)
	other, _ := r.pair("ipad")
	id, id2 := store.NewID(), store.NewID()
	got := r.set(dev, phonewire.PushSet{Revision: 5, Notifications: target("aa"), Follow: []string{id}})
	if !got.Applied || got.NotifiesNot != phonewire.NotifiesNoServer {
		t.Errorf("push.set = %+v", got)
	}
	r.server(proto.CapAINotices)
	if got := r.set(dev, phonewire.PushSet{Revision: 4}); got.Applied || !got.Notifies {
		t.Errorf("an older one = %+v", got)
	}
	r.set(other, phonewire.PushSet{Revision: 1, Follow: []string{id2}, // without notifications it is told of no done
		Activities: []phonewire.PushActivity{{ID: randomID(), Conversation: id2, Token: "bb", Environment: phonewire.EnvProduction, Topic: "x"}}})
	var w proto.PushWanted
	if err := r.Dir.readJSON(proto.PushWantedName, &w); err != nil || !w.Notify || !slices.Equal(w.Follow, []string{id}) || !slices.Equal(w.Activities, []string{id2}) {
		t.Errorf("wanted.json = %+v, %v", w, err)
	}
	for what, s := range map[string]phonewire.PushSet{
		"no token": {Revision: 9, Notifications: target("xyz\n")}, "no conversation": {Revision: 9, Follow: []string{"x"}}, "no revision": {},
	} {
		_, err := r.ask(dev, s, nil, nil)
		wantCode(t, what, err, proto.CodeInvalid)
	}
	// A device that is gone while it asks leaves nothing behind.
	if _, err := r.Remove("ipad", "", &Terminal{Out: &strings.Builder{}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Dir.changePush(other.ID, func(p *phonewire.PushDevice) {}); err != errGone {
		t.Errorf("changing the part of a removed device: %v", err)
	}
}

func TestATestPushReachesTheDeviceThatAsks(t *testing.T) {
	r, a, dev, k := pushRig(t)
	_, err := r.ask(dev, phonewire.PushTest{}, nil, nil)
	wantCode(t, "without a token", err, phonewire.CodeNoToken)
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	var got phonewire.PushTestReply
	if _, err := r.ask(dev, phonewire.PushTest{}, nil, &got); err != nil || got.Delivery.State != phonewire.DeliverySent || got.Delivery.Status != 200 {
		t.Fatalf("push.test = %+v, %v", got, err)
	}
	if p := r.open(k, a.got[0]); p.Kind != phonewire.KindTest || p.Device != dev.ID || p.Version != phonewire.Version {
		t.Errorf("the payload is %+v", p)
	}
	// A token Apple calls gone is told, and forgotten.
	a.says = func(int, Push) (int, string, error) { return 410, "Unregistered", nil }
	if _, err := r.ask(dev, phonewire.PushTest{}, nil, &got); err != nil || got.Delivery.State != phonewire.DeliveryFailed || got.Delivery.Reason != "Unregistered" || got.Delivery.Attempts != 1 {
		t.Errorf("push.test = %+v, %v", got, err)
	}
	_, err = r.ask(dev, phonewire.PushTest{}, nil, nil)
	wantCode(t, "with a token that is gone", err, phonewire.CodeNoToken)
	var st phonewire.PushStatusReply
	if _, err := r.ask(dev, phonewire.PushStatus{}, nil, &st); err != nil || st.Last == nil || st.Last.Status != 410 {
		t.Errorf("push.status = %+v, %v", st, err)
	}
	r.Push = nil
	_, err = r.ask(dev, phonewire.PushTest{}, nil, nil)
	wantCode(t, "without a key", err, phonewire.CodeNoKey)
}

func TestAQuestionIsToldWithItsTextWhileItIsOpen(t *testing.T) {
	r, a, dev, k := pushRig(t)
	id := store.NewID()
	r.record(id, r.root, func(rec *store.Record) { rec.Project, rec.Worktree = "api", "login" })
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	first, second := strings.Repeat("1", 32), strings.Repeat("2", 32)
	open := []harness.Request{
		{ID: "r1", Token: first, Kind: "approval", Title: "Bash", Text: "rm x", Decisions: []string{"allow", "deny"}},
		{ID: "r2", Token: second, Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q1", Text: "Which?", Options: []harness.Option{{Label: "A", Description: "The\nfirst " + strings.Repeat("ö", 200)}, {Label: "B"}}}}},
	}
	r.host(id, []string{wire.FeatureStateLimit, wire.FeatureRequestToken}, func(m proto.Msg) (any, error) {
		if m.T != wire.TypeState {
			return nil, errors.New("not asked")
		}
		return wire.StateReply{State: conv.State{ID: id, Requests: open}}, nil
	})
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "q-" + second, Conversation: id, Pane: "p1", Agent: proto.AgentAI, Status: proto.StatusBlocked, Title: "Login", Cwd: r.root, Waits: 2}
	if res := r.SendJob(t.Context(), job); res != (proto.PushResult{Sent: 1}) {
		t.Fatalf("the result is %+v", res)
	}
	p := r.open(k, a.got[0])
	want := &phonewire.PayloadQuestion{Request: "r2", Token: second, ID: "q1", Text: "Which?", Options: []string{"A", "B"}}
	if p.Question == nil || p.Question.Text != want.Text || p.Question.Token != want.Token || p.Question.ID != "q1" || !slices.Equal(p.Question.Options, want.Options) || p.Question.More {
		t.Errorf("the question is %+v", p.Question)
	}
	// What an answer means is one short line, beside the label it is of.
	if d := p.Question.Details; len(d) != 2 || !strings.HasPrefix(d[0], "The first öö") || !strings.HasSuffix(d[0], "ö…") || len(d[0]) > maxDetail || d[1] != "" {
		t.Errorf("the details are %q", d)
	}
	if p.Conversation != id || p.Project != "api" || p.Worktree != "login" || p.Waits != 2 || p.Kind != phonewire.KindQuestion || p.Title != "Login" || p.Pane != "p1" {
		t.Errorf("the payload is %+v", p)
	}
	if a.got[0].Priority != phonewire.PriorityNow || a.got[0].Target.Token != "aa" || !store.Valid(a.got[0].ID) {
		t.Errorf("the push is %+v", a.got[0])
	}
	job.Notice = "q-" + first
	r.SendJob(t.Context(), job)
	if q := r.open(k, a.got[1]).Question; q == nil || q.Text != "Bash\nrm x" || q.ID != "" || !slices.Equal(q.Options, []string{"allow", "deny"}) || q.Details != nil {
		t.Errorf("the approval is %+v", q)
	}
	job.Notice = "q-" + strings.Repeat("3", 32)
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipAnswered || len(a.got) != 2 {
		t.Errorf("one that was answered: %+v", res)
	}
}

func TestAnOlderHostIsAskedForItsTurn(t *testing.T) {
	r, a, dev, k := pushRig(t)
	id := store.NewID()
	r.record(id, r.root, nil)
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	pending := &wire.Pending{Kind: harness.RequestQuestion, Questions: []harness.Question{{ID: "q", Text: "Go on?"}}}
	r.host(id, nil, func(m proto.Msg) (any, error) {
		return wire.TurnReply{Status: wire.TurnNeedsYou, PendingQuestion: pending}, nil
	})
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "q-1", Conversation: id, Cwd: r.root}
	if res := r.SendJob(t.Context(), job); res.Sent != 1 {
		t.Fatalf("%+v", res)
	}
	if q := r.open(k, a.got[0]).Question; q == nil || q.Text != "Go on?" || q.Token != "" {
		t.Errorf("the question is %+v", q)
	}
	pending = nil
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipAnswered {
		t.Errorf("one that was answered: %+v", res)
	}
}

func TestADoneIsToldToWhoFollowsWithTheFinalMessage(t *testing.T) {
	r, a, dev, k := pushRig(t)
	other, _ := r.pair("ipad")
	id := store.NewID()
	r.record(id, r.root, func(rec *store.Record) {
		rec.LastTurn = &store.LastTurn{Ref: "t9", Also: []harness.TurnRef{"t8"}, Status: harness.TurnOK, Final: "From the record"}
	})
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa"), Follow: []string{id}})
	r.set(other, phonewire.PushSet{Revision: 1, Notifications: target("bb")})
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeDone, Notice: "t-1", Conversation: id, Turn: "t8", Cwd: r.root}
	if res := r.SendJob(t.Context(), job); res.Sent != 1 || len(a.got) != 1 || a.got[0].Target.Token != "aa" {
		t.Fatalf("%+v, %d pushes", res, len(a.got))
	}
	if p := r.open(k, a.got[0]); p.Final != "From the record" || p.Kind != phonewire.KindDone {
		t.Errorf("the payload is %+v", p)
	}
	latest := harness.TurnRef("t8")
	r.host(id, nil, func(m proto.Msg) (any, error) {
		var q wire.Turn
		m.Decode(&q)
		if q.Turn == "" {
			return wire.TurnReply{Status: wire.TurnIdle, Turn: latest}, nil
		}
		return wire.TurnReply{Status: wire.TurnIdle, Turn: q.Turn, TurnStatus: harness.TurnOK, FinalMessage: strings.Repeat("Done. ", 1000)}, nil
	})
	if res := r.SendJob(t.Context(), job); res.Sent != 1 {
		t.Fatalf("%+v", res)
	}
	if p := r.open(k, a.got[1]); !strings.HasPrefix(p.Final, "Done. ") || !p.Cut {
		t.Errorf("the final message is %q, cut %v", p.Final, p.Cut)
	}
	latest = "t10"
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipAnswered {
		t.Errorf("after another turn began: %+v", res)
	}
	job.Conversation, job.Event = store.NewID(), proto.NoticeDone
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipNoDevice {
		t.Errorf("one that nobody follows: %+v", res)
	}
}

func TestAnAgentWithoutDevtoolsAIIsToldByItsPane(t *testing.T) {
	r, a, dev, k := pushRig(t)
	main := r.project("api")
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	res := r.SendJob(t.Context(), proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "p-1", Pane: "p3", Agent: proto.AgentCodex, Title: "codex", Cwd: main})
	if res.Sent != 1 {
		t.Fatalf("%+v", res)
	}
	if p := r.open(k, a.got[0]); p.Pane != "p3" || p.Conversation != "" || p.Project != "api" || p.Worktree != "main" || p.Question != nil {
		t.Errorf("the payload is %+v", p)
	}
}

func TestPushesAreTriedAgainOnlyWhenItCanHelp(t *testing.T) {
	r, a, dev, _ := pushRig(t)
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeFailed, Notice: "t-1", Cwd: r.root}
	revision := int64(0)
	for what, c := range map[string]struct {
		says        func(n int, p Push) (int, string, error)
		tries, sent int
		gone        bool
	}{
		"a server that is busy once": {func(n int, p Push) (int, string, error) { return []int{503, 200}[n-1], "", nil }, 2, 1, false},
		"no answer at all":           {func(int, Push) (int, string, error) { return 0, "", errors.New("no route") }, 3, 0, false},
		"too many requests":          {func(int, Push) (int, string, error) { return 429, "TooManyRequests", nil }, 3, 0, false},
		"a body Apple does not take": {func(int, Push) (int, string, error) { return 400, "BadTopic", nil }, 1, 0, false},
		"a token of another build":   {func(int, Push) (int, string, error) { return 400, "BadDeviceToken", nil }, 1, 0, true},
		"a token that is gone":       {func(int, Push) (int, string, error) { return 410, "Unregistered", nil }, 1, 0, true},
	} {
		revision++
		r.set(dev, phonewire.PushSet{Revision: revision, Notifications: target("aa")})
		a.got, a.says = nil, c.says
		res := r.SendJob(t.Context(), job)
		if len(a.got) != c.tries || res.Sent != c.sent || (res.Error == "") != (c.sent == 1) {
			t.Errorf("%s: %d tries, %+v", what, len(a.got), res)
		}
		for _, p := range a.got {
			if p.ID != a.got[0].ID {
				t.Errorf("%s: the tries have several ids", what)
			}
		}
		ps, err := r.Dir.pushState()
		if err != nil || (ps.Devices[dev.ID].Set.Notifications == nil) != c.gone {
			t.Errorf("%s: the token is kept %v, %v", what, !c.gone, err)
		}
		if d := ps.Devices[dev.ID].Last; d == nil || d.Attempts != c.tries || (d.State == phonewire.DeliverySent) != (c.sent == 1) {
			t.Errorf("%s: the delivery is %+v", what, d)
		}
	}
	if err := r.Dir.locked(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(r.Dir.path(phonewire.LogFile))
	if !strings.Contains(string(log), "push notice failed sent=1") {
		t.Errorf("the log says\n%s", log)
	}
}

func TestALiveActivityIsUpdatedInPlaceOfANotification(t *testing.T) {
	r, a, dev, _ := pushRig(t)
	id, act := store.NewID(), randomID()
	r.record(id, r.root, nil)
	want := phonewire.PushSet{Revision: 1, Notifications: target("aa"),
		Activities: []phonewire.PushActivity{{ID: act, Conversation: id, Token: "cc", Environment: phonewire.EnvProduction, Topic: "org.example.app"}}}
	r.set(dev, want)
	aps := func(p Push) phonewire.ActivityAPS {
		t.Helper()
		var b phonewire.ActivityBody
		if err := json.Unmarshal(p.Body, &b); err != nil || !p.Activity || p.Target.Token != "cc" {
			t.Fatalf("no update of the activity: %+v, %v", p, err)
		}
		return b.APS
	}
	since := time.Now().Add(-time.Minute)
	job := proto.PushJob{Kind: proto.PushActivity, Conversation: id, Status: proto.StatusWorking, Since: since.UnixMilli(), Cwd: r.root}
	if res := r.SendJob(t.Context(), job); res.Sent != 1 || len(a.got) != 1 {
		t.Fatalf("%+v", res)
	}
	got := aps(a.got[0])
	if got.State != (phonewire.ContentState{State: phonewire.ActivityWorking, Since: since.Unix(), ID: act}) || got.Alert != nil || got.Event != "update" ||
		got.StaleDate-got.Timestamp != phonewire.StaleSeconds || a.got[0].Priority != phonewire.PriorityLater {
		t.Errorf("the update is %+v", got)
	}

	// A question goes to the activity, with an alert, and nowhere else.
	r.host(id, []string{wire.FeatureStateLimit, wire.FeatureRequestToken}, func(m proto.Msg) (any, error) {
		return wire.StateReply{State: conv.State{Requests: []harness.Request{{ID: "r", Token: strings.Repeat("1", 32)}}}}, nil
	})
	question := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeQuestion, Notice: "q-" + strings.Repeat("1", 32), Conversation: id, Cwd: r.root, Status: proto.StatusBlocked}
	a.got = nil
	if res := r.SendJob(t.Context(), question); res.Sent != 1 || len(a.got) != 1 {
		t.Fatalf("%+v, %d pushes", res, len(a.got))
	}
	if got := aps(a.got[0]); got.State.State != phonewire.ActivityNeedsYou || got.Alert == nil || a.got[0].Priority != phonewire.PriorityNow {
		t.Errorf("the update is %+v", got)
	}
	// Apple refuses the activity: the notification goes out, and the token
	// is forgotten.
	a.got = nil
	a.says = func(_ int, p Push) (int, string, error) {
		if p.Activity {
			return 410, "Unregistered", nil
		}
		return 200, "", nil
	}
	if res := r.SendJob(t.Context(), question); res.Sent != 1 || len(a.got) != 2 || a.got[1].Activity {
		t.Errorf("%+v, %d pushes", res, len(a.got))
	}
	if ps, _ := r.Dir.pushState(); len(ps.Devices[dev.ID].Set.Activities) != 0 || ps.Devices[dev.ID].Set.Notifications == nil {
		t.Errorf("what is kept: %+v", ps.Devices[dev.ID].Set)
	}

	// The conversation ended: so does the activity, once.
	a.says, a.got = nil, nil
	want.Revision++
	r.set(dev, want)
	r.ai.RemoveRunFile(os.Getpid())
	job.Status = proto.StatusIdle
	if res := r.SendJob(t.Context(), job); res.Sent != 1 {
		t.Fatalf("%+v", res)
	}
	if got := aps(a.got[0]); got.Event != phonewire.ActivityEnd || got.State.State != phonewire.ActivityEnded {
		t.Errorf("the update is %+v", got)
	}
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipNoDevice {
		t.Errorf("after the end: %+v", res)
	}
}

// TestALiveActivityAloneIsToldQuestionsAndFailures: a device that takes no
// notifications has asked for the activity all the same.
func TestALiveActivityAloneIsToldQuestionsAndFailures(t *testing.T) {
	r, a, dev, _ := pushRig(t)
	id := store.NewID()
	r.record(id, r.root, func(rec *store.Record) {
		rec.LastTurn = &store.LastTurn{Ref: "t1", Status: harness.TurnFailed, Err: "no credit"}
	})
	r.set(dev, phonewire.PushSet{Revision: 1, Follow: []string{id},
		Activities: []phonewire.PushActivity{{ID: randomID(), Conversation: id, Token: "cc", Environment: phonewire.EnvProduction, Topic: "org.example.app"}}})
	r.host(id, nil, func(m proto.Msg) (any, error) {
		return wire.TurnReply{Turn: "t1", Status: wire.TurnNeedsYou, PendingQuestion: &wire.Pending{Kind: harness.RequestQuestion}}, nil
	})
	job := proto.PushJob{Kind: proto.PushNotice, Notice: "n-1", Conversation: id, Turn: "t1", Cwd: r.root}
	for event, state := range map[string]string{proto.NoticeQuestion: phonewire.ActivityNeedsYou, proto.NoticeFailed: phonewire.ActivityFailed} {
		a.got, job.Event = nil, event
		if res := r.SendJob(t.Context(), job); res != (proto.PushResult{Sent: 1}) || len(a.got) != 1 {
			t.Errorf("%s: %+v, %d pushes", event, res, len(a.got))
			continue
		}
		var b phonewire.ActivityBody
		if err := json.Unmarshal(a.got[0].Body, &b); err != nil || !a.got[0].Activity || b.APS.State.State != state || b.APS.Alert == nil || a.got[0].Priority != phonewire.PriorityNow {
			t.Errorf("%s: the update is %+v, %v", event, b.APS, err)
		}
	}
	// A done rings for a device that takes notifications alone; the job of
	// the activity shows it.
	a.got, job.Event = nil, proto.NoticeDone
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipNoDevice {
		t.Errorf("a done: %+v", res)
	}
	// Of another conversation it is told nothing.
	job.Conversation, job.Event = store.NewID(), proto.NoticeQuestion
	if res := r.SendJob(t.Context(), job); res.Skipped != proto.PushSkipNoDevice {
		t.Errorf("a question elsewhere: %+v", res)
	}
}

// TestNoTryGoesToAPhoneThatWasRemovedMeanwhile: what waits for its next
// try, or has not had its first, stops with the pairing and the token.
func TestNoTryGoesToAPhoneThatWasRemovedMeanwhile(t *testing.T) {
	id := store.NewID()
	activity := phonewire.PushActivity{ID: randomID(), Conversation: id, Token: "cc", Environment: phonewire.EnvProduction, Topic: "org.example.app"}
	remove := func(r *rig, _ phonewire.Device) {
		if _, err := r.Remove("iphone", "", &Terminal{Out: &strings.Builder{}}); err != nil {
			t.Error(err)
		}
	}
	off := func(r *rig, dev phonewire.Device) {
		if err := r.Dir.changePush(dev.ID, func(p *phonewire.PushDevice) { p.Set = phonewire.PushSet{Revision: 2} }); err != nil {
			t.Error(err)
		}
	}
	unreadable := func(r *rig, _ phonewire.Device) { r.write(r.Dir.path(phonewire.DevicesFile), "{") }
	for what, c := range map[string]struct {
		set    phonewire.PushSet
		during func(*rig, phonewire.Device)
	}{
		"a notification, removed":                {phonewire.PushSet{Notifications: target("aa")}, remove},
		"a notification, turned off":             {phonewire.PushSet{Notifications: target("aa")}, off},
		"a notification, devices.json is broken": {phonewire.PushSet{Notifications: target("aa")}, unreadable},
		"an activity, removed":                   {phonewire.PushSet{Notifications: target("aa"), Activities: []phonewire.PushActivity{activity}}, remove},
		"an activity, ended":                     {phonewire.PushSet{Activities: []phonewire.PushActivity{activity}}, off},
	} {
		r, a, dev, _ := pushRig(t)
		r.record(id, r.root, nil)
		c.set.Revision = 1
		r.set(dev, c.set)
		a.says = func(int, Push) (int, string, error) {
			c.during(r, dev)
			c.during = func(*rig, phonewire.Device) {}
			return 503, "", nil
		}
		job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeFailed, Notice: "t-1", Conversation: id, Cwd: r.root}
		if res := r.SendJob(t.Context(), job); res.Sent != 0 || res.Error == "" || len(a.got) != 1 {
			t.Errorf("%s: %+v after %d tries", what, res, len(a.got))
		}
	}
	// Removed between the choice of the devices and the first try.
	r, a, dev, _ := pushRig(t)
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	k, err := r.pushKey()
	if err != nil {
		t.Fatal(err)
	}
	remove(r, dev)
	if d, _ := r.deliver(t.Context(), k, dev, Push{Target: *target("aa")}, nil); d.State != phonewire.DeliveryFailed || d.Reason == "" || len(a.got) != 0 {
		t.Errorf("a first try after the removal: %+v, %d pushes", d, len(a.got))
	}
}

func TestWithoutAKeyNothingIsSent(t *testing.T) {
	r, a, dev, _ := pushRig(t)
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("aa")})
	r.Push = nil
	if res := r.SendJob(t.Context(), proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeFailed, Notice: "t-1"}); res.Skipped != proto.PushSkipNoKey || len(a.got) != 0 {
		t.Errorf("%+v", res)
	}
}

// TestCurlIsGivenTheRequestOnItsInputAlone runs the whole way to a fake
// curl: what Apple would be asked, and that no argument shows any of it.
func TestCurlIsGivenTheRequestOnItsInputAlone(t *testing.T) {
	r, _, dev, _ := pushRig(t)
	r.Sender = nil
	dir := filepath.Join(r.home, "curl")
	r.write(filepath.Join(dir, "curl"), `#!/bin/sh
n=$(ls "$(dirname "$0")" | wc -l | tr -d ' ')
printf '%s\n' "$@" > "$(dirname "$0")/args.$n"
cat > "$(dirname "$0")/in.$n"
if [ -e "$(dirname "$0")/expired" ]; then
	rm "$(dirname "$0")/expired"
	printf '{"reason":"ExpiredProviderToken"}\n403'
else
	printf '\n200'
fi
`)
	r.Curl = filepath.Join(dir, "curl")
	os.Chmod(r.Curl, 0o755)
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("abcdef")})
	send := func() (args, in []string) {
		t.Helper()
		for _, f := range []string{"args", "in"} {
			old, _ := filepath.Glob(filepath.Join(dir, f+".*"))
			for _, p := range old {
				os.Remove(p)
			}
		}
		var got phonewire.PushTestReply
		if _, err := r.ask(dev, phonewire.PushTest{}, nil, &got); err != nil || got.Delivery.State != phonewire.DeliverySent {
			t.Fatalf("push.test = %+v, %v", got, err)
		}
		for _, f := range []struct {
			name string
			to   *[]string
		}{{"args", &args}, {"in", &in}} {
			files, _ := filepath.Glob(filepath.Join(dir, f.name+".*"))
			slices.Sort(files)
			for _, p := range files {
				b, _ := os.ReadFile(p)
				*f.to = append(*f.to, string(b))
			}
		}
		return args, in
	}
	args, in := send()
	if len(args) != 1 || args[0] != "-q\n--config\n-\n" {
		t.Errorf("curl was started with %q", args)
	}
	for _, want := range []string{
		`url = "https://api.sandbox.push.apple.com/3/device/abcdef"`, `header = "apns-topic: org.example.app"`, `header = "apns-push-type: alert"`,
		`header = "apns-priority: 10"`, "\nhttp2\n",
	} {
		if !strings.Contains(in[0], want) {
			t.Errorf("curl was not told %s:\n%s", want, in[0])
		}
	}
	bearer := regexp.MustCompile(`authorization: bearer ([A-Za-z0-9_.-]+)`)
	token := bearer.FindStringSubmatch(in[0])[1]
	checkJWT(t, r, token)
	if m := regexp.MustCompile(`apns-expiration: (\d+)`).FindStringSubmatch(in[0]); m == nil {
		t.Error("no time at which the push ends")
	} else if n, _ := strconv.ParseInt(m[1], 10, 64); n < time.Now().Unix()+3500 || n > time.Now().Unix()+3700 {
		t.Errorf("it ends at %d", n)
	}
	// The next push has the same token, and one after Apple called it
	// expired another.
	if _, in := send(); bearer.FindStringSubmatch(in[0])[1] != token {
		t.Error("a new token was made")
	}
	r.write(filepath.Join(dir, "expired"), "")
	_, in = send()
	if len(in) != 2 || bearer.FindStringSubmatch(in[0])[1] != token || bearer.FindStringSubmatch(in[1])[1] == token {
		t.Errorf("after an expired token: %d requests", len(in))
	}
	// Another key makes another token at once.
	r.withKey(t)
	k, err := r.pushKey()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := r.providerToken(k, "")
	if err != nil || !k.made(fresh) {
		t.Errorf("with a new key: %v", err)
	}
}

// TestNoSecondRequestGoesToAPhoneThatWasRemovedDuringTheFirst: Apple calls
// the token of the machine expired, and the phone is gone before the request
// is made again.
func TestNoSecondRequestGoesToAPhoneThatWasRemovedDuringTheFirst(t *testing.T) {
	r, _, dev, _ := pushRig(t)
	r.Sender = nil
	r.set(dev, phonewire.PushSet{Revision: 1, Notifications: target("abcdef")})
	dir := filepath.Join(r.home, "curl")
	r.Curl = filepath.Join(dir, "curl")
	r.write(r.Curl, `#!/bin/sh
cat > /dev/null
echo x >> "`+dir+`/ran"
printf '{"version":1,"devices":[]}' > "`+r.Dir.path(phonewire.DevicesFile)+`"
printf '{"reason":"ExpiredProviderToken"}\n403'
`)
	os.Chmod(r.Curl, 0o755)
	job := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeFailed, Notice: "t-1", Cwd: r.root}
	if res := r.SendJob(t.Context(), job); res.Sent != 0 || res.Error == "" {
		t.Errorf("%+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ran")); strings.Count(string(b), "x") != 1 {
		t.Errorf("%d requests were made", strings.Count(string(b), "x"))
	}
}

func checkJWT(t *testing.T, r *rig, token string) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the token is %q", token)
	}
	head, _ := base64.RawURLEncoding.DecodeString(parts[0])
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	var c struct {
		Iss string
		Iat int64
	}
	if string(head) != `{"alg":"ES256","kid":"ABCDE12345"}` || json.Unmarshal(claims, &c) != nil || c.Iss != "TEAM123456" || time.Since(time.Unix(c.Iat, 0)).Abs() > time.Minute {
		t.Errorf("the token says %s %s", head, claims)
	}
	k, err := r.pushKey()
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&k.key.PublicKey, h[:], bigInt(sig[:32]), bigInt(sig[32:])) {
		t.Error("the token is not signed with the key")
	}
}

func TestAKeyThatCannotBeReadIsNoKey(t *testing.T) {
	r, _, _, _ := pushRig(t)
	line, _ := r.Push()
	good := line.KeyPath
	r.write(filepath.Join(r.home, "text"), "hello")
	for path, want := range map[string]string{"~/key.p8": "", good: "", "key.p8": "not absolute", "~/none": "does not exist", "~/text": "no .p8 file"} {
		line.KeyPath = path
		r.Push = nil
		l := *line
		r.Options.Push = func() (*config.PhonePush, error) { return &l, nil }
		_, err := r.pushKey()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
	}
}
