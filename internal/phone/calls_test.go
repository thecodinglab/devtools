package phone

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/config"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

func TestInfoNamesWhatThisBuildDoes(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	t.Setenv("PATH", filepath.Join(r.home, "bin"))
	r.write(filepath.Join(r.home, "bin", "claude"), "")
	os.Chmod(filepath.Join(r.home, "bin", "claude"), 0o755)

	var got phonewire.InfoReply
	if _, err := r.ask(dev, phonewire.Info{}, nil, &got); err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, m := range phonewire.Methods {
		all = append(all, m.Name)
	}
	if !slices.Equal(got.Methods, all) {
		t.Errorf("the methods are %q", got.Methods)
	}
	if got.Protocol != phonewire.Version || got.Version != "test" || got.Device.ID != dev.ID || got.Device.Name != "iphone" || got.Machine == "" {
		t.Errorf("info = %+v", got)
	}
	if got.Server.Running || got.Notifies || got.NotifiesNot != phonewire.NotifiesNoKey {
		t.Errorf("without a server and a key: %+v", got)
	}
	if len(got.Harnesses) != 2 || !got.Harnesses[0].Available || got.Harnesses[1].Available {
		t.Errorf("the harnesses are %+v", got.Harnesses)
	}

	// A build without git's part says so, and answers unsupported.
	r.Merge = nil
	r.server(proto.CapStateGet)
	r.withKey(t)
	if _, err := r.ask(dev, phonewire.Info{}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(got.Methods, phonewire.MethodWorktreeMerge) {
		t.Error("a method that is not there is named")
	}
	if !got.Server.Running || got.Server.Version != "9.9" || got.NotifiesNot != phonewire.NotifiesOldServer {
		t.Errorf("with an old server: %+v", got)
	}
	_, err := r.ask(dev, phonewire.WorktreeMerge{}, nil, nil)
	wantCode(t, "a method that is not there", err, proto.CodeUnsupported)
}

func TestACallAnswersOnlyTheMethodOfItsChannel(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	var in, out bytes.Buffer
	proto.WriteMsg(&in, proto.Request(1, phonewire.PushStatus{}))
	r.Serve(dev.ID, "call info", &in, &out)
	out.ReadString('\n')
	m, err := proto.ReadMsg(&out)
	if rep, ok := proto.AsReply(m); err != nil || !ok || rep.Code != proto.CodeInvalid {
		t.Errorf("the answer is %+v, %v", rep, err)
	}
	in.Reset()
	proto.WriteMsg(&in, proto.Request(1, unknownMethod{}))
	out.Reset()
	r.Serve(dev.ID, "call worktree.fly", &in, &out)
	out.ReadString('\n')
	m, err = proto.ReadMsg(&out)
	if rep, ok := proto.AsReply(m); err != nil || !ok || rep.Code != proto.CodeUnsupported {
		t.Errorf("the answer is %+v, %v", rep, err)
	}
}

type unknownMethod struct{}

func (unknownMethod) Type() string { return "worktree.fly" }

// --- items ---

func (r *rig) log(id string, items ...store.Entry) {
	r.t.Helper()
	l, err := r.ai.OpenItemLog(id)
	if err != nil {
		r.t.Fatal(err)
	}
	defer l.Close()
	for _, e := range items {
		e.At = time.Now()
		if err := l.Append(e); err != nil {
			r.t.Fatal(err)
		}
	}
}

func text(id string, segment int, s string) store.Entry {
	return store.Entry{Segment: segment, Item: harness.Item{ID: id, Type: harness.ItemAgent, Text: s}}
}

func ids(items []harness.Item) (out []string) {
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

func TestItemsPagesBackwardsThroughTheLog(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	id := store.NewID()
	r.record(id, r.root, func(rec *store.Record) {
		rec.Project, rec.Worktree = "api", "main"
		rec.Segments = append(rec.Segments, store.Segment{Harness: harness.Codex, Model: "gpt"})
	})
	var all []store.Entry
	for i := range 10 {
		all = append(all, text(fmt.Sprintf("i%d", i), i/6, fmt.Sprintf("text %d", i)))
	}
	all = append(all, text("i3", 0, "text 3 again")) // written twice: as it was last, where it was first
	r.log(id, all...)

	var got phonewire.ItemsReply
	if _, err := r.ask(dev, phonewire.Items{Conversation: id, Limit: 4}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if want := []string{"i6", "i7", "i8", "i9"}; !slices.Equal(ids(got.Items), want) || got.First != 6 {
		t.Errorf("the last ones are %v from %d", ids(got.Items), got.First)
	}
	if len(got.Segments) != 1 || got.Segments[0].Harness != harness.Codex || got.Segments[0].AtItem != 0 {
		t.Errorf("their segments are %+v", got.Segments)
	}
	c := got.Conversation
	if c.ID != id || c.Live || c.Status != "ended" || c.Project != "api" || c.Harness != harness.Codex {
		t.Errorf("the conversation is %+v", c)
	}
	got = phonewire.ItemsReply{}
	if _, err := r.ask(dev, phonewire.Items{Conversation: id, Limit: 5, Before: "i7"}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if want := []string{"i2", "i3", "i4", "i5", "i6"}; !slices.Equal(ids(got.Items), want) || got.Items[1].Text != "text 3 again" {
		t.Errorf("before i7: %v, %+v", ids(got.Items), got.Items)
	}
	if len(got.Segments) != 2 || got.Segments[1].AtItem != 4 {
		t.Errorf("their segments are %+v", got.Segments)
	}
	got = phonewire.ItemsReply{}
	if _, err := r.ask(dev, phonewire.Items{Conversation: id, Before: "i0"}, nil, &got); err != nil || len(got.Items) != 0 || got.First != 0 {
		t.Errorf("before the first: %+v, %v", got, err)
	}

	_, err := r.ask(dev, phonewire.Items{Conversation: id, Before: "gone"}, nil, nil)
	wantCode(t, "before an item that is not there", err, phonewire.CodeNoItem)
	_, err = r.ask(dev, phonewire.Items{Conversation: id, Item: "gone"}, nil, nil)
	wantCode(t, "an item that is not there", err, phonewire.CodeNoItem)
	_, err = r.ask(dev, phonewire.Items{Conversation: store.NewID()}, nil, nil)
	wantCode(t, "a conversation that is not there", err, phonewire.CodeNoConversation)
	_, err = r.ask(dev, phonewire.Items{Conversation: "../x"}, nil, nil)
	wantCode(t, "no id", err, proto.CodeInvalid)
}

func TestItemsCutsWhatIsLargeAndReadsItWholeWhenAsked(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	id := store.NewID()
	r.record(id, r.root, nil)
	big := strings.Repeat("long ", 200_000)
	r.log(id, text("a", 0, "first"), text("b", 0, big), text("c", 0, big), text("d", 0, "last"))
	var got phonewire.ItemsReply
	if _, err := r.ask(dev, phonewire.Items{Conversation: id, Bytes: 100_000}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got.Items), []string{"c", "d"}) || !slices.Equal(got.Cut, []string{"c"}) || got.First != 2 {
		t.Errorf("within 100,000 bytes: %v from %d, cut %v", ids(got.Items), got.First, got.Cut)
	}
	got = phonewire.ItemsReply{}
	if _, err := r.ask(dev, phonewire.Items{Conversation: id, Item: "b"}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 1 || got.Items[0].Text != big || len(got.Cut) != 0 {
		t.Errorf("alone it has %d bytes, cut %v", len(got.Items[0].Text), got.Cut)
	}
}

// --- images ---

var png, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

func TestAnImageGoesUpAndComesBack(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	var put phonewire.ImagePutReply
	if _, err := r.ask(dev, phonewire.ImagePut{Name: "shot.png", Size: int64(len(png))}, png, &put); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(put.Path); err != nil || !bytes.Equal(b, png) || !strings.HasPrefix(put.Path, r.ai.Images()+"/") {
		t.Fatalf("it lies at %s, %v", put.Path, err)
	}
	for name, q := range map[string]struct {
		q  phonewire.ImagePut
		in []byte
	}{
		"a text":         {phonewire.ImagePut{Name: "a.png", Size: 5}, []byte("hello")},
		"a path":         {phonewire.ImagePut{Name: "../a.png", Size: int64(len(png))}, png},
		"a dot file":     {phonewire.ImagePut{Name: ".profile", Size: int64(len(png))}, png},
		"too large":      {phonewire.ImagePut{Name: "a.png", Size: phonewire.MaxImage + 1}, png},
		"no size":        {phonewire.ImagePut{Name: "a.png"}, png},
		"less than said": {phonewire.ImagePut{Name: "a.png", Size: int64(len(png)) + 1}, png},
	} {
		_, err := r.ask(dev, q.q, q.in, nil)
		wantCode(t, name, err, proto.CodeInvalid)
	}

	id := store.NewID()
	r.record(id, r.root, nil)
	secret := filepath.Join(r.home, "secret.png")
	r.write(secret, "not an image")
	r.log(id, store.Entry{Item: harness.Item{ID: "u", Type: harness.ItemUser, ImagePaths: []string{put.Path, secret, filepath.Join(r.home, "gone.png")}}})
	var got phonewire.ImageGetReply
	rest, err := r.ask(dev, phonewire.ImageGet{Conversation: id, Item: "u"}, nil, &got)
	if err != nil || !bytes.Equal(rest, png) || got.Size != int64(len(png)) || got.MediaType != "image/png" || got.Name != "shot.png" {
		t.Errorf("image.get = %+v and %d bytes, %v", got, len(rest), err)
	}
	for what, q := range map[string]phonewire.ImageGet{
		"a file that is no image": {Conversation: id, Item: "u", Index: 1}, "a file that is gone": {Conversation: id, Item: "u", Index: 2},
		"no such image": {Conversation: id, Item: "u", Index: 3}, "before the first": {Conversation: id, Item: "u", Index: -1},
		"no such item": {Conversation: id, Item: "x"},
	} {
		_, err := r.ask(dev, q, nil, nil)
		wantCode(t, what, err, phonewire.CodeNoItem)
	}
}

// --- worktrees ---

func TestOnlyWorktreesOfARootAreReached(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	outside := filepath.Join(r.home, "other")
	r.write(filepath.Join(outside, "x"), "")
	r.git(outside, "init", "-q")
	into := filepath.Join(r.root, "link")
	if err := os.Symlink(main, into); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, r.root, filepath.Join(r.root, "api"), "api/main", main + "/../../../other", main + "/gone", "", "/"} {
		_, err := r.ask(dev, phonewire.WorktreeDiff{Path: path}, nil, nil)
		wantCode(t, path, err, phonewire.CodeNoWorktree)
		_, err = r.ask(dev, phonewire.WorktreePlan{Path: path}, nil, nil)
		wantCode(t, path, err, phonewire.CodeNoWorktree)
	}
	// By another name it is the same worktree.
	if _, err := r.ask(dev, phonewire.WorktreeDiff{Path: into}, nil, nil); err != nil {
		t.Errorf("through a link: %v", err)
	}
	_, err := r.ask(dev, phonewire.WorktreeDiff{Path: main, File: "../../x"}, nil, nil)
	wantCode(t, "a file outside", err, proto.CodeInvalid)
	_, err = r.ask(dev, phonewire.WorktreeDiff{Path: main, Base: "HEAD~1"}, nil, nil)
	wantCode(t, "a base that is none", err, proto.CodeInvalid)
}

func TestAWorktreeIsMadeOnceAndMerged(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	var made phonewire.WorktreeAddReply
	if _, err := r.ask(dev, phonewire.WorktreeAdd{Project: "api", Branch: "feature/x"}, nil, &made); err != nil {
		t.Fatal(err)
	}
	if !made.Created || made.Branch != "feature/x" || filepath.Dir(made.Path) != filepath.Join(r.root, "api") {
		t.Errorf("worktree.add = %+v", made)
	}
	var again phonewire.WorktreeAddReply
	if _, err := r.ask(dev, phonewire.WorktreeAdd{Root: r.root, Project: "api", Branch: "feature/x"}, nil, &again); err != nil || again.Created || again.Path != made.Path {
		t.Errorf("a repeat = %+v, %v", again, err)
	}
	r.write(filepath.Join(r.root, "api", "taken", "x"), "")
	for what, q := range map[string]struct {
		q    phonewire.WorktreeAdd
		code string
	}{
		"a directory in the way": {phonewire.WorktreeAdd{Project: "api", Branch: "taken"}, phonewire.CodeExists},
		"no commit":              {phonewire.WorktreeAdd{Project: "api", Branch: "y", From: "nothing"}, phonewire.CodeNoBranch},
		"no project":             {phonewire.WorktreeAdd{Project: "none", Branch: "y"}, proto.CodeInvalid},
		"a project outside":      {phonewire.WorktreeAdd{Project: "../api", Branch: "y"}, proto.CodeInvalid},
		"an option for git":      {phonewire.WorktreeAdd{Project: "api", Branch: "--force"}, proto.CodeInvalid},
		"a root that is none":    {phonewire.WorktreeAdd{Root: r.home, Project: "api", Branch: "y"}, proto.CodeInvalid},
		"no branch":              {phonewire.WorktreeAdd{Project: "api"}, proto.CodeInvalid},
	} {
		_, err := r.ask(dev, q.q, nil, nil)
		wantCode(t, what, err, q.code)
	}

	r.write(filepath.Join(made.Path, "b.go"), "package a\n")
	var plan phonewire.WorktreePlanReply
	if _, err := r.ask(dev, phonewire.WorktreePlan{Path: made.Path}, nil, &plan); err != nil {
		t.Fatal(err)
	}
	kinds := func(bs []phonewire.Blocker) (out []string) {
		for _, b := range bs {
			out = append(out, b.Kind)
			if b.Text == "" {
				t.Errorf("%s comes without words", b.Kind)
			}
		}
		return out
	}
	if want := []string{phonewire.BlockWorktreeDirty, phonewire.BlockNothing}; !slices.Equal(kinds(plan.Blockers), want) {
		t.Errorf("the blockers are %v, want %v", kinds(plan.Blockers), want)
	}
	r.git(made.Path, "add", ".")
	r.git(made.Path, "commit", "-q", "-m", "add b")

	// An agent that works there blocks, and is told by its pane.
	s := r.server(proto.CapStateGet)
	s.set(func(snap *proto.Snapshot) {
		snap.Agents = []proto.Agent{{Pane: "p7", Kind: proto.AgentClaude, Status: proto.StatusWorking, Cwd: made.Path + "/sub", Title: "Busy"}}
	})
	if err := os.MkdirAll(made.Path+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	plan = phonewire.WorktreePlanReply{}
	if _, err := r.ask(dev, phonewire.WorktreePlan{Path: made.Path}, nil, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Blockers) != 1 || plan.Blockers[0].Kind != phonewire.BlockAgent || plan.Blockers[0].Pane != "p7" {
		t.Errorf("with an agent: %+v", plan.Blockers)
	}
	merge := phonewire.WorktreeMerge{Path: made.Path, Head: plan.Head, Main: plan.Main, Style: phonewire.StyleSquash, Message: "x (#1)", Remove: true}
	_, err := r.ask(dev, merge, nil, nil)
	wantCode(t, "a merge while an agent works", err, phonewire.CodeBlocked)
	s.set(func(snap *proto.Snapshot) { snap.Agents[0].Status = proto.StatusIdle })

	stale := merge
	stale.Main = strings.Repeat("0", 40)
	_, err = r.ask(dev, stale, nil, nil)
	wantCode(t, "another main", err, phonewire.CodeMoved)
	for what, q := range map[string]func(*phonewire.WorktreeMerge){
		"a short head": func(q *phonewire.WorktreeMerge) { q.Head = "HEAD" }, "no style": func(q *phonewire.WorktreeMerge) { q.Style = "" },
		"no message": func(q *phonewire.WorktreeMerge) { q.Message = " \n" },
	} {
		bad := merge
		q(&bad)
		_, err := r.ask(dev, bad, nil, nil)
		wantCode(t, what, err, proto.CodeInvalid)
	}

	var done phonewire.WorktreeMergeReply
	if _, err := r.ask(dev, merge, nil, &done); err != nil {
		t.Fatal(err)
	}
	if done.Main != r.git(main, "rev-parse", "HEAD") || done.Main == plan.Main || !done.Removed || done.Repeated || done.Commits != 1 {
		t.Errorf("the merge = %+v", done)
	}
	if _, err := os.Stat(filepath.Join(main, "b.go")); err != nil {
		t.Error("main has not the file")
	}
	// The reply was lost: the worktree is gone, and the answer the same.
	var twice phonewire.WorktreeMergeReply
	if _, err := r.ask(dev, merge, nil, &twice); err != nil || !twice.Repeated || twice.Main != done.Main {
		t.Errorf("a repeat = %+v, %v", twice, err)
	}
}

func TestAnAgentOutsideAPaneAndOneNobodyCanAskBlockToo(t *testing.T) {
	r := newRig(t)
	main := r.project("api")
	id := store.NewID()
	r.record(id, main, func(rec *store.Record) { rec.StatusLast = "working" })
	r.host(id, nil, nil)
	got, err := r.agentsIn(t.Context(), []string{main})
	if err != nil || len(got) != 1 || got[0].Conversation != id || got[0].Status != proto.StatusWorking {
		t.Errorf("without a server: %+v, %v", got, err)
	}
	// The server knows it, as idle by now.
	s := r.server(proto.CapStateGet)
	s.set(func(snap *proto.Snapshot) {
		snap.Hosts = []proto.AIHost{{Conversation: id, Status: proto.StatusIdle, Cwd: main}}
	})
	if got, err := r.agentsIn(t.Context(), []string{main}); err != nil || len(got) != 0 {
		t.Errorf("with a server that knows better: %+v, %v", got, err)
	}
	s.set(func(snap *proto.Snapshot) { snap.Hosts[0].Status = proto.StatusBlocked })
	if got, err := r.agentsIn(t.Context(), []string{main}); err != nil || len(got) != 1 {
		t.Errorf("one that waits: %+v, %v", got, err)
	}
	if got, err := r.agentsIn(t.Context(), []string{r.home + "/dev/apiX"}); err != nil || len(got) != 0 {
		t.Errorf("elsewhere: %+v, %v", got, err)
	}
}

// --- ai.start ---

func TestAConversationIsStartedInAPaneOnce(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	id := store.NewID()
	q := phonewire.AIStart{Conversation: id, Cwd: main, Harness: harness.Claude, Model: "opus", Prompt: "hi", Title: "Hello"}
	_, err := r.ask(dev, q, nil, nil)
	wantCode(t, "without a server", err, phonewire.CodeNoServer)
	if _, err := os.Stat(r.ai.PreparedPath(id)); err == nil {
		t.Error("a conversation was prepared that nothing will start")
	}

	s := r.server(proto.CapStateGet, proto.CapAIOpen)
	s.open = func(o proto.AIOpen) (proto.AIOpenResult, error) {
		p, err := r.ai.ReadPrepared(id)
		if err != nil || p.Prompt != "hi" || p.Cwd != main || p.Model != "opus" || p.Device != dev.ID {
			t.Errorf("when the pane opens, the prepared conversation is %+v, %v", p, err)
		}
		if o.Cwd != main || o.Name != "api" && o.Name != "api-main" {
			t.Errorf("ai.open = %+v", o)
		}
		r.host(id, nil, nil)
		return proto.AIOpenResult{Pane: "p1", Tab: "t1", Session: "s1", Started: true}, nil
	}
	var got phonewire.AIStartReply
	if _, err := r.ask(dev, q, nil, &got); err != nil || !got.Started || got.Pane != "p1" {
		t.Fatalf("ai.start = %+v, %v", got, err)
	}
	// The server sees the conversation in its pane a little later.
	time.AfterFunc(300*time.Millisecond, func() {
		s.set(func(snap *proto.Snapshot) {
			snap.Agents = []proto.Agent{{Pane: "p1", Kind: proto.AgentAI, Conversation: id}}
		})
	})
	got = phonewire.AIStartReply{}
	if _, err := r.ask(dev, q, nil, &got); err != nil || !got.Started || got.Pane != "p1" || len(s.opens) != 1 {
		t.Errorf("a repeat = %+v, %v, after %d panes", got, err, len(s.opens))
	}
	// One that runs outside every pane has none, and is said at once.
	s.set(func(snap *proto.Snapshot) { snap.Agents, snap.Hosts = nil, []proto.AIHost{{Conversation: id}} })
	got = phonewire.AIStartReply{}
	began := time.Now()
	if _, err := r.ask(dev, q, nil, &got); err != nil || !got.Started || got.Pane != "" || time.Since(began) > paneWait/2 {
		t.Errorf("outside a pane = %+v, %v, after %v", got, err, time.Since(began))
	}
}

func TestAStartThatFailsSaysWhy(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	r.startIn = 600 * time.Millisecond
	s := r.server(proto.CapStateGet, proto.CapAIOpen)
	start := func(change func(*phonewire.AIStart)) (string, phonewire.AIStartReply, error) {
		q := phonewire.AIStart{Conversation: store.NewID(), Cwd: main, Harness: harness.Codex}
		if change != nil {
			change(&q)
		}
		var got phonewire.AIStartReply
		_, err := r.ask(dev, q, nil, &got)
		return q.Conversation, got, err
	}
	for what, c := range map[string]struct {
		pane []proto.Pane
		why  string
	}{
		"a pane that goes on":    {[]proto.Pane{{ID: "p1", State: proto.PaneRunning, Program: "devtools", Busy: true}}, phonewire.WhyTimeout},
		"a pane with a shell":    {[]proto.Pane{{ID: "p1", State: proto.PaneRunning, Program: "-zsh"}}, phonewire.WhyShell},
		"a pane that ended":      {[]proto.Pane{{ID: "p1", State: proto.PaneExited}}, phonewire.WhyShell},
		"a pane that was closed": {nil, phonewire.WhyShell},
	} {
		s.set(func(snap *proto.Snapshot) { snap.Panes = c.pane })
		id, got, err := start(nil)
		if err != nil || got.Started || got.Why != c.why || got.Text == "" || got.Pane != "p1" {
			t.Errorf("%s: %+v, %v", what, got, err)
		}
		if got.Unsent != (c.why == phonewire.WhyShell) {
			t.Errorf("%s: unsent is %v", what, got.Unsent)
		}
		if _, err := r.ai.ReadPrepared(id); err != nil {
			t.Errorf("%s: a repeat has nothing to go on with: %v", what, err)
		}
	}
	// The host says why its harness did not start, before the wait ends;
	// what an earlier start said is no answer.
	s.set(func(snap *proto.Snapshot) {
		snap.Panes = []proto.Pane{{ID: "p1", State: proto.PaneRunning, Program: "devtools", Busy: true}}
	})
	for at, why := range map[time.Duration]string{0: phonewire.WhyFailed, -time.Minute: phonewire.WhyTimeout} {
		s.open = func(q proto.AIOpen) (proto.AIOpenResult, error) {
			if err := r.ai.WriteStartFailure(q.Conversation, store.StartFailure{At: time.Now().Add(at), Text: "not logged in\x1b[2J\nat all"}); err != nil {
				t.Error(err)
			}
			return proto.AIOpenResult{Pane: "p1"}, nil
		}
		_, got, err := start(nil)
		if err != nil || got.Started || got.Why != why || got.Pane != "p1" || got.Unsent != (at == 0) || strings.Contains(got.Text, "not logged in") != (at == 0) || strings.ContainsAny(got.Text, "\x1b\n") {
			t.Errorf("a failure of %v ago: %+v, %v", -at, got, err)
		}
	}
	s.open = nil
	for what, c := range map[string]struct {
		change func(*phonewire.AIStart)
		code   string
	}{
		"a directory outside": {func(q *phonewire.AIStart) { q.Cwd = r.home }, phonewire.CodeNoWorktree},
		"no harness":          {func(q *phonewire.AIStart) { q.Harness = "" }, proto.CodeInvalid},
		"an option":           {func(q *phonewire.AIStart) { q.Model = "--dangerously" }, proto.CodeInvalid},
		"a long prompt":       {func(q *phonewire.AIStart) { q.Prompt = strings.Repeat("x", phonewire.MaxPrompt+1) }, proto.CodeInvalid},
		"an image elsewhere":  {func(q *phonewire.AIStart) { q.Images = []string{filepath.Join(main, "a.go")} }, proto.CodeInvalid},
		"no id":               {func(q *phonewire.AIStart) { q.Conversation = "x" }, proto.CodeInvalid},
		"an id alone":         {func(q *phonewire.AIStart) { q.Cwd, q.Harness = "", "" }, phonewire.CodeNoConversation},
	} {
		_, _, err := start(c.change)
		wantCode(t, what, err, c.code)
	}
	s.open = func(proto.AIOpen) (proto.AIOpenResult, error) {
		return proto.AIOpenResult{}, &CallError{proto.CodeLimit, "full"}
	}
	id, _, err := start(nil)
	wantCode(t, "a server that is full", err, proto.CodeLimit)
	if _, err := os.Stat(r.ai.PreparedPath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the prepared conversation stays: %v", err)
	}
}

// TestAPreparedConversationWhoseImageIsGoneIsPreparedAnew: a repeat goes on
// with what was prepared, unless that can no longer be sent.
func TestAPreparedConversationWhoseImageIsGoneIsPreparedAnew(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	r.startIn = 200 * time.Millisecond
	r.server(proto.CapStateGet, proto.CapAIOpen)
	image := func(dir string) string {
		path := filepath.Join(r.ai.Images(), dir, "a.png")
		r.write(path, "x")
		return path
	}
	q := phonewire.AIStart{Conversation: store.NewID(), Cwd: main, Harness: harness.Claude, Prompt: "first", Images: []string{image("one")}}
	prompt := func(q phonewire.AIStart) string {
		t.Helper()
		if _, err := r.ask(dev, q, nil, nil); err != nil {
			t.Fatal(err)
		}
		p, err := r.ai.ReadPrepared(q.Conversation)
		if err != nil {
			t.Fatal(err)
		}
		return p.Prompt
	}
	prompt(q)
	again := q
	again.Prompt, again.Images = "second", []string{image("two")}
	if got := prompt(again); got != "first" {
		t.Errorf("a repeat prepared %q", got)
	}
	if err := os.Remove(q.Images[0]); err != nil {
		t.Fatal(err)
	}
	if got := prompt(phonewire.AIStart{Conversation: q.Conversation}); got != "first" {
		t.Errorf("the id alone prepared %q", got)
	}
	if got := prompt(again); got != "second" {
		t.Errorf("without the image the conversation is still %q", got)
	}

	// A host tried in between: it could not read the image, and left its
	// record, in which nothing was sent.
	left := func(change func(*store.Record)) {
		t.Helper()
		r.record(q.Conversation, main, func(rec *store.Record) {
			rec.Title, rec.EndpointGen = "first", 1
			if change != nil {
				change(rec)
			}
		})
	}
	hasRecord := func() bool { _, err := r.ai.ReadRecord(q.Conversation); return err == nil }
	third := q
	third.Prompt, third.Images = "third", []string{image("three")}
	left(nil)
	if got := prompt(third); got != "second" || !hasRecord() {
		t.Errorf("a repeat of what the next start sends prepared %q, its record is there: %v", got, hasRecord())
	}
	if err := os.Remove(again.Images[0]); err != nil {
		t.Fatal(err)
	}
	if got := prompt(phonewire.AIStart{Conversation: q.Conversation}); got != "second" || !hasRecord() {
		t.Errorf("the id alone prepared %q, its record is there: %v", got, hasRecord())
	}
	for what, change := range map[string]func(*store.Record){
		"may have been sent": func(rec *store.Record) { rec.Clients = []store.Client{{ID: q.Conversation}} },
		"was sent":           func(rec *store.Record) { rec.Clients = []store.Client{{ID: q.Conversation, Ref: "t1"}} },
		"had a turn":         func(rec *store.Record) { rec.Turns = 1 },
	} {
		left(change)
		if got := prompt(third); got != "second" || !hasRecord() {
			t.Errorf("a message that %s was replaced by %q, its record is there: %v", what, got, hasRecord())
		}
	}
	// A host that runs it is left alone.
	left(nil)
	lock, err := r.ai.Lock(q.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	got := prompt(third)
	lock.Release()
	if got != "second" || !hasRecord() {
		t.Errorf("under the lock of a host it prepared %q, its record is there: %v", got, hasRecord())
	}
	if got := prompt(third); got != "third" || hasRecord() {
		t.Errorf("without the image, and nothing sent, the conversation is still %q, its record is there: %v", got, hasRecord())
	}

	// The prepared conversation ran out after a day: its record alone would
	// start one without the message.
	left(nil)
	if err := r.ai.RemovePrepared(q.Conversation); err != nil {
		t.Fatal(err)
	}
	if got := prompt(third); got != "third" || hasRecord() {
		t.Errorf("after a day it prepared %q, its record is there: %v", got, hasRecord())
	}
}

// TestAStartSaysWhatBecameOfItsMessage: a request whose message is not the
// one that was prepared, or whose message may have been lost with a host, is
// told so, with the host there and without.
func TestAStartSaysWhatBecameOfItsMessage(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	r.startIn = 200 * time.Millisecond
	s := r.server(proto.CapStateGet, proto.CapAIOpen)
	image := func(what string) []string {
		path := filepath.Join(r.ai.Images(), store.NewID(), "a.png")
		r.write(path, what)
		return []string{path}
	}
	gone := image("x")
	id := store.NewID()
	if err := r.ai.WritePrepared(&store.Prepared{ID: id, Cwd: main, Harness: harness.Claude, Prompt: "lost", Images: gone, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	os.Remove(gone[0])

	// All of them see that the image is gone.
	qs, got := make([]phonewire.AIStart, 6), make([]phonewire.AIStartReply, 6)
	var all sync.WaitGroup
	for i := range qs {
		qs[i] = phonewire.AIStart{Conversation: id, Cwd: main, Harness: harness.Claude, Prompt: fmt.Sprint("message ", i), Images: image("x")}
		all.Go(func() {
			if _, err := r.ask(dev, qs[i], nil, &got[i]); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	p, err := r.ai.ReadPrepared(id)
	if err != nil {
		t.Fatal(err)
	}
	for i, q := range qs {
		want := phonewire.FirstOther
		if q.Prompt == p.Prompt {
			want = ""
		}
		if got[i].First != want {
			t.Errorf("%q is prepared, and %q was told %q", p.Prompt, q.Prompt, got[i].First)
		}
	}

	unsent := false
	first := func(q phonewire.AIStart) string {
		t.Helper()
		var got phonewire.AIStartReply
		if _, err := r.ask(dev, q, nil, &got); err != nil {
			t.Fatal(err)
		}
		if got.Unsent != unsent {
			t.Errorf("%+v, want unsent %v", got, unsent)
		}
		return got.First
	}
	own := phonewire.AIStart{Conversation: id, Cwd: main, Harness: harness.Claude, Prompt: p.Prompt, Images: image("x")}
	other := own
	other.Prompt = "another"
	alone := phonewire.AIStart{Conversation: id}
	for _, c := range []struct {
		what         string
		change       func(*store.Record)
		same, by, id string
	}{
		{"before a host", nil, "", phonewire.FirstOther, ""},
		{"whose host ended while it sent", func(rec *store.Record) { rec.Clients = []store.Client{{ID: id}} }, phonewire.FirstUncertain, phonewire.FirstOther, phonewire.FirstUncertain},
		{"that was sent again", func(rec *store.Record) { rec.Clients = []store.Client{{ID: id}, {ID: store.NewID(), Ref: "t2"}} }, "", phonewire.FirstOther, ""},
		{"that was sent", func(rec *store.Record) { rec.Clients = []store.Client{{ID: id, Ref: "t1"}} }, "", phonewire.FirstOther, ""},
	} {
		if c.change != nil {
			r.record(id, main, func(rec *store.Record) { rec.First = p.First; c.change(rec) })
		}
		unsent = c.change == nil
		if a, b, d := first(own), first(other), first(alone); a != c.same || b != c.by || d != c.id {
			t.Errorf("a message %s: %q, another one %q, the id alone %q", c.what, a, b, d)
		}
	}
	// With its host there, and the file gone as after a message that went.
	r.record(id, main, func(rec *store.Record) { rec.First, rec.Clients = p.First, []store.Client{{ID: id}} })
	if err := r.ai.RemovePrepared(id); err != nil {
		t.Fatal(err)
	}
	r.host(id, nil, nil)
	s.set(func(snap *proto.Snapshot) { snap.Hosts = []proto.AIHost{{Conversation: id}} })
	if a, b := first(own), first(other); a != phonewire.FirstUncertain || b != phonewire.FirstOther {
		t.Errorf("with a host: %q, another one %q", a, b)
	}
}

func TestAConversationThatStoppedIsResumedWhereItWas(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	r.startIn = 300 * time.Millisecond
	s := r.server(proto.CapStateGet, proto.CapAIOpen)
	s.set(func(snap *proto.Snapshot) {
		snap.Panes = []proto.Pane{{ID: "p1", State: proto.PaneRunning, Busy: true}}
	})
	cwd := filepath.Join(r.home, "anywhere") // its own directory, in a root or not
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	id, gone := store.NewID(), store.NewID()
	r.record(id, cwd, nil)
	r.record(gone, filepath.Join(r.home, "gone"), nil)
	if _, err := r.ask(dev, phonewire.AIStart{Conversation: id}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.opens) != 1 || s.opens[0].Cwd != cwd || s.opens[0].Conversation != id {
		t.Errorf("ai.open = %+v", s.opens)
	}
	if _, err := os.Stat(r.ai.PreparedPath(id)); err == nil {
		t.Error("a conversation with a record was prepared")
	}
	_, err := r.ask(dev, phonewire.AIStart{Conversation: gone}, nil, nil)
	wantCode(t, "a directory that is gone", err, proto.CodeNoDir)
}

// withKey gives the machine a key for Apple's service.
func (r *rig) withKey(t *testing.T) {
	path := writeP8(t, r.home)
	r.Push = func() (*config.PhonePush, error) {
		return &config.PhonePush{KeyPath: path, KeyID: "ABCDE12345", TeamID: "TEAM123456"}, nil
	}
}
