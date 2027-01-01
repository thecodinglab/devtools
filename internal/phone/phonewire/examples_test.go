package phonewire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/proto"
	"devtools/internal/testkit/golden"
)

// The examples of testdata, which the Swift module Wire decodes too. go
// test -update writes them.
//
//	wire/<method>[-variant].json     a request
//	wire/ok-<method>[-variant].json  its ok
//	wire/err-<code>.json             an err
//	wire/enroll.*.json               the messages of a pairing
//	files/*.json                     the files of <state>/phone
//	push/*.json                      what Apple's service is sent, and payloads

const (
	exConv   = "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"
	exAt     = 1798537260000 // 2026-12-29T09:41:00Z
	exDevice = "00112233445566778899aabbccddeeff"
	exToken  = "5f0c9a1be27d4c3f8a6e0d1c2b3a4958"
	exHead   = "1f2e3d4c5b6a79880716253443526170f1e2d3c4"
	exMain   = "a0b1c2d3e4f5061728394a5b6c7d8e9f01122334"
	exTree   = "/home/me/dev/atlas/fix-login"
)

func fill(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

// example is a message or a file: exactly one of Request, OK and File.
type example struct {
	Name    string
	Request proto.Typed
	OK      any
	Code    string
	File    any
}

func exDelivery() Delivery {
	return Delivery{At: exAt, State: DeliverySent, Status: 200, Attempts: 1}
}

func exPushSet() PushSet {
	return PushSet{
		Revision:      exAt,
		Notifications: &PushTarget{Token: strings.Repeat("0a1b", 16), Environment: EnvProduction, Topic: "com.example.devtools"},
		Follow:        []string{exConv},
		Activities: []PushActivity{{
			ID: "8899aabbccddeeff0011223344556677", Conversation: exConv, Token: strings.Repeat("c3d4", 40),
			Environment: EnvProduction, Topic: "com.example.devtools",
		}},
	}
}

func exPayload(kind string) Payload {
	p := Payload{
		Version: Version, Device: exDevice, Event: EventID("q-"+exToken, exDevice), At: exAt, Kind: kind,
		Machine: "atlas", Project: "shop", Worktree: "fix-login", Title: "Fix the login form",
		Conversation: exConv, Pane: "p7", Waits: 2,
	}
	switch kind {
	case KindQuestion:
		p.Question = &PayloadQuestion{
			Request: "toolu_01", Token: exToken, ID: "Which database should the tests use?",
			Text: "Which database should the tests use?", Options: []string{"SQLite", "Postgres"},
			Details: []string{"Fast, and in memory. No server is needed.", "What production runs. Needs Docker."},
		}
	case KindFailed:
		p.Error = "API Error: 529 overloaded"
	case KindDone:
		p.Final = "The form keeps what you typed. All tests pass."
	case KindTest:
		p = Payload{Version: Version, Device: exDevice, Event: EventID("test", exDevice), At: exAt, Kind: KindTest, Machine: "atlas"}
	}
	return p
}

func examples() []example {
	diff := WorktreeDiffReply{
		Base: DiffBase{Kind: BaseMain, Ref: "main", Commit: exMain}, Additions: 3, Deletions: 1,
		Files: []DiffFile{
			{Path: "login.go", Op: OpModify, Additions: 2, Deletions: 1, Hunks: []DiffHunk{{
				OldStart: 10, OldLines: 2, NewStart: 10, NewLines: 3, Section: "func login() error {",
				Lines: []DiffLine{
					{Op: LineContext, Old: 10, New: 10, Text: "\tuser := form.User"},
					{Op: LineDelete, Old: 11, Text: "\treturn nil", Spans: []DiffSpan{{1, 7, "accent"}, {8, 11, "warning"}}, Emph: []DiffSpan{{8, 11, ""}}},
					{Op: LineAdd, New: 11, Text: "\t// größer als vorher", Spans: []DiffSpan{{1, 24, "comment"}}},
					{Op: LineAdd, New: 12, Text: "\treturn check(user)", Spans: []DiffSpan{{1, 7, "accent"}, {8, 13, "strong bold"}}, Emph: []DiffSpan{{8, 19, ""}}},
				},
			}}},
			{Path: "logo.png", Op: OpAdd, Binary: true},
			{Path: "docs/login.md", OldPath: "docs/signin.md", Op: OpRename},
			{Path: "go.sum", Op: OpModify, Additions: 1, Truncated: true},
		},
	}
	plan := WorktreePlanReply{
		Project: "shop", Branch: "fix/login", Head: exHead, MainBranch: "main", MainPath: "/home/me/dev/shop/main", Main: exMain, Base: exMain,
		Commits: []PlanCommit{{Commit: exHead, Subject: "keep what was typed in the login form", Author: "Example", At: exAt}},
		Count:   1, Behind: 0, Files: 2, Additions: 3, Deletions: 1, Message: "keep what was typed in the login form",
	}
	blocked := plan
	blocked.Behind = 4
	blocked.Blockers = []Blocker{
		{Kind: BlockMainDirty, Path: "/home/me/dev/shop/main", Count: 2, Text: "main has 2 uncommitted files"},
		{Kind: BlockAgent, Path: exTree, Conversation: exConv, Pane: "p7", Title: "Fix the login form", Status: proto.StatusWorking, Since: exAt, Text: "an agent works in fix-login"},
		{Kind: BlockMergeCommits, Style: StyleRebase, Text: "the branch holds merge commits, which a rebase drops"},
	}
	blocked.Conflicts = []Conflict{{File: "login.go", Kind: "content", Lines: []LineRange{{11, 18}, {40, 40}}}, {File: "old.go", Kind: "delete"}}
	turn := &LastTurn{Ref: "t1", Status: harness.TurnOK, Final: "All tests pass."}
	info := ConversationInfo{
		ID: exConv, Title: "Fix the login form", Cwd: exTree, Project: "shop", Worktree: "fix-login", Harness: harness.Claude,
		Model: "opus", Status: conv.Ended, Updated: exAt, LastTurn: turn,
	}
	set := exPushSet()
	deliv := exDelivery()
	bad := Delivery{At: exAt, State: DeliveryFailed, Status: 400, Reason: "BadDeviceToken", Attempts: 1}
	return []example{
		{Name: "info", Request: Info{}},
		{Name: "info-probe", Request: Info{Probe: true}},
		{Name: "ok-info", OK: InfoReply{
			Protocol: Version, Version: "0.1.0+59c9b4b", Machine: "atlas", OS: "linux",
			Device: DeviceInfo{ID: exDevice, Name: "iphone", Paired: exAt}, Methods: []string{MethodInfo, MethodItems},
			Harnesses: []HarnessInfo{{Harness: harness.Claude, Available: true}, {Harness: harness.Codex}},
			Server:    ServerInfo{Running: true, Version: "0.1.0+59c9b4b"}, NotifiesNot: NotifiesNoKey,
		}},
		{Name: "ok-info-probe", OK: InfoReply{
			Protocol: Version, Version: "0.1.0+59c9b4b", Machine: "atlas", OS: "darwin",
			Device: DeviceInfo{ID: exDevice, Name: "iphone", Paired: exAt}, Methods: []string{MethodInfo, "some.later.method"},
			Harnesses: []HarnessInfo{
				{Harness: harness.Claude, Available: true, Version: "2.1.0", LoggedIn: true, Models: []ModelInfo{{ID: "opus", Efforts: []string{"low", "high"}}, {ID: "haiku"}}},
				{Harness: harness.Codex, Error: "codex is not installed"},
			},
			Server: ServerInfo{Running: true, Version: "0.1.0+59c9b4b"}, Notifies: true,
		}},
		{Name: "items", Request: Items{Conversation: exConv}},
		{Name: "items-before", Request: Items{Conversation: exConv, Before: "i61", Limit: 60, Bytes: 256 << 10}},
		{Name: "items-one", Request: Items{Conversation: exConv, Item: "i7"}},
		{Name: "ok-items", OK: ItemsReply{
			Items: []harness.Item{
				{ID: "i60", Turn: "t1", Type: harness.ItemUser, State: harness.ItemDone, Text: "Fix the login form", Images: 1, ImagePaths: []string{"/tmp/a.png"}},
				{ID: "i61", Turn: "t1", Type: harness.ItemAgent, State: harness.ItemDone, Text: "All tests pass."},
			},
			First: 59, Cut: []string{"i60"}, Segments: []conv.Segment{{Harness: harness.Claude, Model: "opus"}}, Conversation: info,
		}},
		{Name: "ok-items-empty", OK: ItemsReply{Items: []harness.Item{}, Conversation: ConversationInfo{ID: exConv, Title: "", Cwd: "/", Harness: harness.Codex, Status: conv.Idle, Updated: exAt, Live: true}}},
		{Name: "push.set", Request: set},
		{Name: "push.set-none", Request: PushSet{Revision: exAt + 1}},
		{Name: "ok-push.set", OK: PushSetReply{Applied: true, Notifies: true}},
		{Name: "ok-push.set-old", OK: PushSetReply{NotifiesNot: NotifiesNoServer}},
		{Name: "push.test", Request: PushTest{}},
		{Name: "ok-push.test", OK: PushTestReply{Delivery: deliv}},
		{Name: "ok-push.test-refused", OK: PushTestReply{Delivery: bad}},
		{Name: "push.status", Request: PushStatus{}},
		{Name: "ok-push.status", OK: PushStatusReply{Notifies: true, Last: &bad, LastActivity: &deliv}},
		{Name: "ok-push.status-never", OK: PushStatusReply{NotifiesNot: NotifiesNoKey}},
		{Name: "ai.start", Request: AIStart{Conversation: exConv, Cwd: exTree, Harness: harness.Claude, Model: "opus", Effort: "high", Prompt: "Fix the login form", Images: []string{"/home/me/.local/state/devtools/ai/images/x/photo.jpg"}, Title: "Fix the login form"}},
		{Name: "ai.start-resume", Request: AIStart{Conversation: exConv}},
		{Name: "ok-ai.start", OK: AIStartReply{Pane: "p7", Started: true}},
		{Name: "ok-ai.start-failed", OK: AIStartReply{Pane: "p7", Why: WhyFailed, Text: "claude is not logged in", Unsent: true}},
		{Name: "ok-ai.start-uncertain", OK: AIStartReply{Pane: "p7", Started: true, First: FirstUncertain}},
		{Name: "ok-ai.start-other", OK: AIStartReply{Pane: "p7", Started: true, First: FirstOther}},
		{Name: "worktree.add", Request: WorktreeAdd{Root: "/home/me/dev", Project: "shop", Branch: "fix/login", From: "main"}},
		{Name: "ok-worktree.add", OK: WorktreeAddReply{Path: exTree, Branch: "fix/login", Created: true}},
		{Name: "image.put", Request: ImagePut{Name: "photo.jpg", Size: 1234567}},
		{Name: "ok-image.put", OK: ImagePutReply{Path: "/home/me/.local/state/devtools/ai/images/x/photo.jpg"}},
		{Name: "image.get", Request: ImageGet{Conversation: exConv, Item: "i60", Index: 0}},
		{Name: "ok-image.get", OK: ImageGetReply{Name: "photo.jpg", MediaType: "image/jpeg", Size: 1234567}},
		{Name: "worktree.diff", Request: WorktreeDiff{Path: exTree}},
		{Name: "worktree.diff-file", Request: WorktreeDiff{Path: exTree, Base: BaseUncommitted, File: "go.sum"}},
		{Name: "ok-worktree.diff", OK: diff},
		{Name: "worktree.plan", Request: WorktreePlan{Path: exTree}},
		{Name: "ok-worktree.plan", OK: plan},
		{Name: "ok-worktree.plan-blocked", OK: blocked},
		{Name: "worktree.merge", Request: WorktreeMerge{Path: exTree, Head: exHead, Main: exMain, Style: StyleRebase}},
		{Name: "worktree.merge-squash", Request: WorktreeMerge{Path: exTree, Head: exHead, Main: exMain, Style: StyleSquash, Message: "keep what was typed\n\nAlso on a failure.", Remove: true}},
		{Name: "ok-worktree.merge", OK: WorktreeMergeReply{Main: exHead, Commits: 1, Removed: true}},
		{Name: "ok-worktree.merge-unfinished", OK: WorktreeMergeReply{Main: exHead, Branch: exMain, Commits: 1, Unfinished: []Unfinished{{Step: StepReset, Text: "the branch changed while main was merged"}}, Repeated: true}},
		{Name: "err-moved", Code: CodeMoved},
		{Name: "enroll.keys", Request: EnrollKeys{SSHKey: append([]byte{4}, fill(64, 0x11)...), PushKey: fill(32, 0x22), Name: "iPhone", App: "0.1 (1)"}},
		{Name: "ok-enroll.keys", OK: EnrollChallenge{Challenge: fill(32, 0x33), SignKey: fill(32, 0x44)}},
		{Name: "enroll.proof", Request: EnrollProof{Signature: fill(64, 0x55)}},
		{Name: "ok-enroll.proof", OK: struct{}{}},
		{Name: "enroll.done", Request: EnrollDone{Device: exDevice, Name: "iphone"}},
		{Name: "enroll.refused", Request: EnrollRefused{Code: CodeRefused, Text: "the words were not confirmed"}},

		{Name: "devices", File: Devices{Version: DevicesVersion,
			Devices: []Device{{ID: exDevice, Name: "iphone", SSHKey: append([]byte{4}, fill(64, 0x11)...), PushKey: fill(32, 0x22), Paired: exAt}},
			Revoked: []Revoked{{ID: "ffeeddccbbaa99887766554433221100", At: exAt},
				{ID: "00ffeeddccbbaa998877665544332211", At: exAt, Name: "old", KeyHash: strings.Repeat("ab", 32), Machines: []string{"desktop"}}}}},
		{Name: "channel", File: Channel{Device: exDevice, Start: 1798537200000000, Command: "relay " + exConv, Pid: 4242, At: exAt}},
		{Name: "push", File: PushState{Devices: map[string]PushDevice{exDevice: {Set: set, Last: &deliv}}}},
		{Name: "apns", File: ProviderToken{KeyID: "ABC123DEFG", TeamID: "DEF123GHIJ", Token: "header.claims.signature", Made: exAt / 1000}},
		{Name: "merges", File: Merges{Merges: []MergeDone{{At: exAt, Path: exTree, Head: exHead, Main: exMain, Style: StyleRebase, Reply: WorktreeMergeReply{Main: exHead, Commits: 1}}}}},

		{Name: "payload-question", File: exPayload(KindQuestion)},
		{Name: "payload-failed", File: exPayload(KindFailed)},
		{Name: "payload-done", File: exPayload(KindDone)},
		{Name: "payload-test", File: exPayload(KindTest)},
		{Name: "activity-needs-you", File: ActivityBody{ActivityAPS{Timestamp: exAt / 1000, Event: ActivityUpdate, State: ContentState{ActivityNeedsYou, exAt / 1000, "8899aabbccddeeff0011223344556677"}, StaleDate: exAt/1000 + StaleSeconds, Alert: &ActivityAlert{AlertTitle, AlertBody, "default"}}}},
		{Name: "activity-ended", File: ActivityBody{ActivityAPS{Timestamp: exAt / 1000, Event: ActivityEnd, State: ContentState{ActivityEnded, exAt / 1000, "8899aabbccddeeff0011223344556677"}, DismissalDate: exAt/1000 + 60}}},
	}
}

// encoded is the file of an example and its content, one line.
func (e example) encoded(t *testing.T) (path string, b []byte) {
	t.Helper()
	switch {
	case e.Request != nil:
		id := uint64(1)
		switch e.Request.Type() {
		case TypeEnrollProof:
			id = 2
		case TypeEnrollDone, TypeEnrollRefused:
			id = 0
		}
		return "wire/" + e.Name, proto.Request(id, e.Request).Body
	case e.OK != nil:
		id := uint64(1)
		if e.Name == "ok-enroll.proof" {
			id = 2
		}
		return "wire/" + e.Name, proto.OKReply(id, e.OK).Body
	case e.Code != "":
		return "wire/" + e.Name, proto.ErrReply(1, e.Code, "main has moved since the plan").Body
	}
	b, err := json.Marshal(e.File)
	if err != nil {
		t.Fatal(err)
	}
	dir := "files/"
	if strings.HasPrefix(e.Name, "payload") || strings.HasPrefix(e.Name, "activity") {
		dir = "push/"
	}
	return dir + e.Name, b
}

func TestTheExamplesAreWhatTheTypesEncodeAndDecodeTo(t *testing.T) {
	want := map[string]bool{}
	for _, e := range examples() {
		path, b := e.encoded(t)
		file := filepath.Join("testdata", path+".json")
		want[file] = true
		check(t, file, append(slices.Clone(b), '\n'))
		// What was encoded decodes to the same value.
		v := any(e.Request)
		if e.Request == nil {
			v = e.OK
		}
		if v == nil {
			v = e.File
		}
		if v == nil {
			continue
		}
		p := reflect.New(reflect.TypeOf(v))
		if err := json.Unmarshal(b, p.Interface()); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got := p.Elem().Interface(); !reflect.DeepEqual(got, v) {
			t.Errorf("%s decodes to\n%+v\nwant\n%+v", path, got, v)
		}
	}
	for _, m := range Methods {
		for _, prefix := range []string{"", "ok-"} {
			if !want[filepath.Join("testdata", "wire", prefix+m.Name+".json")] {
				t.Errorf("no example %s%s", prefix, m.Name)
			}
		}
	}
	for _, dir := range []string{"wire", "files", "push"} {
		files, err := filepath.Glob(filepath.Join("testdata", dir, "*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !want[f] {
				t.Errorf("%s belongs to no example: remove it", f)
			}
		}
	}
}

// check compares b with the file, or writes it under -update.
func check(t *testing.T, file string, b []byte) {
	t.Helper()
	if golden.Updating() {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (go test -update writes it)", err)
	}
	if !bytes.Equal(got, b) {
		t.Errorf("%s holds\n%s\nwant\n%s", file, got, b)
	}
}

func TestParseCommandTakesTheFourWordsAndNothingElse(t *testing.T) {
	for _, c := range []Command{{WordBridge, ""}, {WordEnroll, ""}, {WordRelay, exConv}, {WordCall, "push.set"}} {
		if got, err := ParseCommand(c.String()); err != nil || got != c {
			t.Errorf("%q: %+v, %v", c.String(), got, err)
		}
	}
	for _, s := range []string{"", "bridge ", " bridge", "bridge x", "relay", "relay ", "relay  x", "call a b", "shell", "relay ../x", "call $(id)", "relay A", "call a;b", "call a\nb", "relay " + strings.Repeat("a", MaxCommand)} {
		if c, err := ParseCommand(s); err == nil {
			t.Errorf("%q is taken as %+v", s, c)
		}
	}
}

func TestAnErrorLineIsOneLineOfBoundedText(t *testing.T) {
	l := ErrorLine(ErrInternal, "a\nb\x1b[0m"+strings.Repeat("é", MaxErrorText))
	if strings.ContainsAny(l, "\n\x1b") || len(l) > len(ErrorPrefix)+len(ErrInternal)+1+MaxErrorText || !strings.HasPrefix(l, "devtools-phone-error internal a b [0mé") {
		t.Errorf("%q", l)
	}
	if ReadyLine != "devtools-phone-ready 1" {
		t.Errorf("%q", ReadyLine)
	}
}

func TestPushSetChecksTokensTopicsAndBounds(t *testing.T) {
	if !exPushSet().Check() {
		t.Error("the example is refused")
	}
	for name, change := range map[string]func(*PushSet){
		"no revision":  func(p *PushSet) { p.Revision = 0 },
		"token":        func(p *PushSet) { p.Notifications.Token = "ab\"\nurl" },
		"upper case":   func(p *PushSet) { p.Notifications.Token = "AB" },
		"odd":          func(p *PushSet) { p.Notifications.Token = "abc" },
		"topic":        func(p *PushSet) { p.Notifications.Topic = "a b" },
		"environment":  func(p *PushSet) { p.Notifications.Environment = "x" },
		"follow":       func(p *PushSet) { p.Follow = make([]string, MaxFollow+1) },
		"activity":     func(p *PushSet) { p.Activities[0].ID = "x" },
		"activity tok": func(p *PushSet) { p.Activities[0].Token = "" },
	} {
		p := exPushSet()
		change(&p)
		if p.Check() {
			t.Errorf("%s is taken", name)
		}
	}
}

func TestEveryPayloadFitsAppleBound(t *testing.T) {
	long := strings.Repeat("ä\"<", 3000)
	for _, kind := range []string{KindQuestion, KindFailed, KindDone, KindTest} {
		p := exPayload(kind)
		p.Title, p.Final, p.Error, p.Machine = long, long, long, long
		if p.Question != nil {
			p.Question.Text, p.Question.Options, p.Question.Details = long, []string{long, "b"}, []string{long, long}
		}
		b := p.Encode()
		var got Payload
		if err := json.Unmarshal(b, &got); err != nil || len(b) > MaxPayload || !got.Cut || got.Kind != kind || got.Conversation != p.Conversation {
			t.Errorf("%s: %d bytes, %v, %+v", kind, len(b), err, got)
		}
		if q := got.Question; q != nil && (len(q.Options) != 0 || q.Details != nil || !q.More || q.Token != exToken) {
			t.Errorf("the question %+v", q)
		}
		if p.Question != nil && (len(p.Question.Options) != 2 || len(p.Question.Details) != 2) {
			t.Error("Encode changed its receiver")
		}
	}
	// What the answers mean goes before a byte of the question does.
	p := exPayload(KindQuestion)
	p.Question.Text = strings.Repeat("w", MaxPayload-len(p.Encode())+len(p.Question.Text))
	if b := p.Encode(); len(b) != MaxPayload || !bytes.Contains(b, []byte(`"details"`)) || bytes.Contains(b, []byte(`"cut"`)) {
		t.Errorf("one that fits: %d bytes, %s", len(b), b)
	}
	p.Question.Text += "w"
	var got Payload
	if err := json.Unmarshal(p.Encode(), &got); err != nil || !got.Cut || got.Question.Text != p.Question.Text || got.Question.Details != nil || len(got.Question.Options) != 2 || got.Question.More {
		t.Errorf("one byte more: %v, %+v", err, got.Question)
	}
	p = exPayload(KindQuestion)
	p.Question.Request = strings.Repeat("x", MaxPayload)
	if b := p.Encode(); len(b) > MaxPayload || !json.Valid(b) {
		t.Errorf("%d bytes", len(b))
	}
	body, err := json.Marshal(NewAPNsBody(p.Event, fill(32, 1), fill(MaxPayload+64+16, 2)))
	if err != nil || len(body) > MaxAPNsBody {
		t.Errorf("the largest body has %d bytes, %v", len(body), err)
	}
	if small := exPayload(KindDone).Encode(); bytes.Contains(small, []byte(`"cut"`)) {
		t.Errorf("a small payload was cut: %s", small)
	}
}

func TestTheWordListIsThatOfBIP39(t *testing.T) {
	list := WordList()
	if len(list) != 2048 || list[0] != "abandon" || list[2047] != "zoo" || !slices.IsSorted(list) {
		t.Fatalf("%d words", len(list))
	}
	if sum := sha256Hex([]byte(wordsText)); sum != "2f5eed53a4727b4bf8880d8f3f199efc90e58503646d9ff8eff3a2ed3b24dbda" {
		t.Errorf("the list has changed: %s", sum)
	}
}

func TestACodeIsReadBackAndAChangedOneRefused(t *testing.T) {
	v := newEnrollVector()
	p, err := ParsePairingCode(" " + v.PairingCode[:40] + "\n" + v.PairingCode[40:] + "\n")
	if err != nil || !reflect.DeepEqual(p, exPairing()) {
		t.Errorf("%+v, %v", p, err)
	}
	for i := range v.PairingCode {
		c := byte('A')
		if v.PairingCode[i] == c {
			c = 'B'
		}
		if _, err := ParsePairingCode(v.PairingCode[:i] + string(c) + v.PairingCode[i+1:]); err == nil {
			t.Fatalf("a code changed at %d is taken", i)
		}
		if _, err := ParsePairingCode(v.PairingCode[:i]); err == nil {
			t.Fatalf("a code cut at %d is taken", i)
		}
	}
	if _, err := ParseKeysCode(v.PairingCode); err == nil {
		t.Error("a pairing code is taken as one of keys")
	}
	none := exPairing()
	none.Addresses = nil
	if _, err := ParsePairingCode(none.String()); err == nil {
		t.Error("a code without an address is taken")
	}
	if exPairing().Expires != time.Unix(exAt/1000, 0).UTC() {
		t.Error("the expiry")
	}
}

func hexOf(b []byte) string { return hex.EncodeToString(b) }
