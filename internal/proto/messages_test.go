package proto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"devtools/internal/testkit/golden"
)

// crossTypes are the message types whose structs live in cross.go (P2-00).
// Their examples are under testdata/wire with the others. Until cross.go
// registers a type, its examples are checked as envelopes only; from then on
// they get the full round trip below.
var crossTypes = map[string]bool{
	"event.agent": true, "ui.hub": true, "ui.switch": true,
	"catalog.watch": true, "catalog.item": true, "catalog.git": true,
	"catalog.error": true, "catalog.done": true, "catalog.stop": true,
	"event.update": true, "input.activity": true,
}

type wireExample struct {
	name string // file name
	body []byte // compact JSON
}

func readWireExamples(t *testing.T) []wireExample {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "wire", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no wire examples under testdata/wire")
	}
	var out []wireExample
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, raw); err != nil {
			t.Fatalf("%s: not JSON: %v", f, err)
		}
		out = append(out, wireExample{name: filepath.Base(f), body: buf.Bytes()})
	}
	return out
}

// dropZero removes, recursively, every object member whose value is a zero
// value (false, 0, "", null, [] or {}). Two encodings that differ only in an
// omitted zero field are the same message to a tolerant receiver.
func dropZero(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			e = dropZero(e)
			if !isZero(e) {
				out[k] = e
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dropZero(e)
		}
		return out
	}
	return v
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(dropZero(va), dropZero(vb))
}

// strictDecode decodes the fields of body other than "t" and "id" into v and
// fails on a field v does not have: an example must not carry a field the
// contract lacks.
func strictDecode(body []byte, v any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	delete(fields, "t")
	delete(fields, "id")
	rest, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(rest))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func TestWireExamplesDecode(t *testing.T) {
	for _, ex := range readWireExamples(t) {
		t.Run(ex.name, func(t *testing.T) {
			// Through the framing, as a peer would send it.
			var framed bytes.Buffer
			if err := WriteMsg(&framed, Msg{Body: ex.body}); err != nil {
				t.Fatal(err)
			}
			m, err := ReadMsg(&framed)
			if err != nil {
				t.Fatalf("ReadMsg: %v", err)
			}
			if ex.name != m.T+".json" && !strings.HasPrefix(ex.name, m.T+"-") {
				t.Fatalf("file %s holds a message of type %s", ex.name, m.T)
			}

			switch m.T {
			case TypeOK, TypeErr:
				checkReplyExample(t, m)
				return
			}
			v, ok := NewMessage(m.T)
			if !ok {
				if crossTypes[m.T] {
					t.Logf("%s: struct not registered yet (cross.go, P2-00); checked as an envelope", m.T)
					return
				}
				t.Fatalf("type %s has no struct", m.T)
			}
			if err := strictDecode(m.Body, v); err != nil {
				t.Fatalf("strict decode into %T: %v", v, err)
			}
			tolerant, _ := NewMessage(m.T)
			if err := m.Decode(tolerant); err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if d, ok := v.(*Delta); ok {
				for i, c := range d.Changes {
					if c.Op != OpPut {
						continue
					}
					if err := strictDecode(c.Value, kindStruct(t, c.Kind)); err != nil {
						t.Fatalf("change %d: value of %s: %v", i, c.Kind, err)
					}
				}
				if err := NewState(Snapshot{Rev: d.Rev - 1}).Apply(*d); err != nil {
					t.Fatalf("Apply: %v", err)
				}
			}

			again := Request(m.ID, v)
			if again.T != m.T || again.ID != m.ID {
				t.Fatalf("encoded as %s id %d", again.T, again.ID)
			}
			if !sameJSON(t, m.Body, again.Body) {
				t.Fatalf("round trip changed the message\n  file: %s\n  back: %s", m.Body, again.Body)
			}
		})
	}
}

func kindStruct(t *testing.T, kind string) any {
	switch kind {
	case KindSession:
		return &Session{}
	case KindTab:
		return &Tab{}
	case KindPane:
		return &Pane{}
	case KindAgent:
		return &Agent{}
	case KindAIHost:
		return &AIHost{}
	}
	t.Fatalf("unknown kind %q", kind)
	return nil
}

func checkReplyExample(t *testing.T, m Msg) {
	t.Helper()
	r, ok := AsReply(m)
	if !ok || m.ID == 0 {
		t.Fatalf("%s is not a reply with an id", m.Body)
	}
	var again Msg
	if m.T == TypeErr {
		var b errBody
		if err := strictDecode(m.Body, &b); err != nil {
			t.Fatalf("err fields: %v", err)
		}
		if r.OK || r.Code == "" || r.Text == "" {
			t.Fatalf("err reply %+v", r)
		}
		again = ErrReply(m.ID, r.Code, r.Text)
	} else {
		var fields map[string]any
		if err := json.Unmarshal(m.Body, &fields); err != nil {
			t.Fatal(err)
		}
		delete(fields, "t")
		delete(fields, "id")
		again = OKReply(m.ID, fields)
	}
	if !sameJSON(t, m.Body, again.Body) {
		t.Fatalf("round trip changed the reply\n  file: %s\n  back: %s", m.Body, again.Body)
	}
}

func TestEveryMessageTypeHasAWireExample(t *testing.T) {
	have := map[string]bool{}
	for _, ex := range readWireExamples(t) {
		var h struct {
			T string `json:"t"`
		}
		if err := json.Unmarshal(ex.body, &h); err != nil {
			t.Fatalf("%s: %v", ex.name, err)
		}
		have[h.T] = true
	}
	types := Types()
	if len(types) < 32 {
		t.Fatalf("only %d message types registered", len(types))
	}
	for _, typ := range append(types, TypeOK, TypeErr) {
		if !have[typ] {
			t.Errorf("message type %s has no example under testdata/wire", typ)
		}
	}
	for typ := range crossTypes {
		if !have[typ] {
			t.Errorf("message type %s of cross.go has no example under testdata/wire", typ)
		}
	}
}

func TestEveryMessageTypeRoundTripsThroughTheFraming(t *testing.T) {
	for _, typ := range Types() {
		v, _ := NewMessage(typ)
		if v.Type() != typ {
			t.Fatalf("struct %T says %s, registered as %s", v, v.Type(), typ)
		}
		var buf bytes.Buffer
		if err := WriteMsg(&buf, Request(5, v)); err != nil {
			t.Fatal(err)
		}
		m, err := ReadMsg(&buf)
		if err != nil || m.T != typ || m.ID != 5 {
			t.Fatalf("%s: got %+v, %v", typ, m, err)
		}
	}
}

func TestResultStructsDecodeFromOK(t *testing.T) {
	cases := []any{
		&SessionOpenResult{Session: "s1", Created: true},
		&SessionCloseResult{Closed: true},
		&TabNewResult{Tab: "t2", Pane: "p3"},
		&TabSelectResult{Tab: "t2"},
		&PaneSplitResult{Pane: "p4"},
		&PaneFocusResult{Moved: true, Pane: "p4"},
		&PaneTextResult{Text: "a\nb", Cut: true},
		&AILaunchResult{Session: "s3", Tab: "t9", Pane: "p57"},
		aiSearchResultExample(),
	}
	for _, want := range cases {
		m := OKReply(9, want)
		got := reflect.New(reflect.TypeOf(want).Elem()).Interface()
		if err := m.Decode(got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%T: got %+v, want %+v", want, got, want)
		}
	}
}

// --- Example rows of 4.2.5 ---

func readRows(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "rows", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []string
	seen := map[string]int{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if line == "" || strings.TrimSpace(line) != line {
			t.Fatalf("%s:%d: empty line or surrounding blanks", name, n)
		}
		row, err := strconv.Unquote(line)
		if err != nil || line[0] != '"' {
			t.Fatalf("%s:%d: not a Go-quoted string: %v", name, n, err)
		}
		if prev, dup := seen[row]; dup {
			t.Fatalf("%s:%d: the row of line %d again", name, n, prev)
		}
		seen[row] = n
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestExampleRowsAreWellFormedFiles(t *testing.T) {
	valid := readRows(t, "valid.txt")
	invalid := readRows(t, "invalid.txt")
	if len(valid) < 20 || len(invalid) < 30 {
		t.Fatalf("%d valid and %d invalid rows; want at least 20 and 30", len(valid), len(invalid))
	}
	inValid := map[string]bool{}
	for i, r := range valid {
		inValid[r] = true
		if err := checkRow(r); err != nil {
			t.Errorf("valid.txt:%d %q: %v", i+1, r, err)
		}
	}
	for i, r := range invalid {
		if inValid[r] {
			t.Errorf("invalid.txt:%d %q is also in valid.txt", i+1, r)
		}
		if checkRow(r) == nil {
			t.Errorf("invalid.txt:%d %q is inside the grammar of 4.2.5", i+1, r)
		}
	}
}

// checkRow is a reference reading of the grammar of 4.2.5, kept in the test
// so the example files are checked against the text of the plan and not
// against the filter they serve.
func checkRow(row string) error {
	if len(row) > MaxRow {
		return fmt.Errorf("longer than %d bytes", MaxRow)
	}
	if !utf8.ValidString(row) {
		return fmt.Errorf("not UTF-8")
	}
	for i := 0; i < len(row); {
		switch {
		case strings.HasPrefix(row[i:], "\x1b[0"):
			n, err := sgrLen(row[i:])
			if err != nil {
				return fmt.Errorf("at %d: %v", i, err)
			}
			i += n
		case strings.HasPrefix(row[i:], "\x1b]8;;"):
			end := strings.Index(row[i+5:], "\x1b\\")
			if end < 0 {
				return fmt.Errorf("at %d: link without ESC \\", i)
			}
			uri := row[i+5 : i+5+end]
			if len(uri) > 2048 {
				return fmt.Errorf("at %d: uri longer than 2048", i)
			}
			for j := 0; j < len(uri); j++ {
				if uri[j] < 0x21 || uri[j] > 0x7e {
					return fmt.Errorf("at %d: byte %#x in a uri", i, uri[j])
				}
			}
			i += 5 + end + 2
		default:
			r, size := utf8.DecodeRuneInString(row[i:])
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				return fmt.Errorf("at %d: control character %U", i, r)
			}
			i += size
		}
	}
	return nil
}

var simpleAttrs = map[string]bool{
	"1": true, "2": true, "3": true, "5": true, "7": true, "8": true, "9": true,
	"4": true, "4:2": true, "4:3": true, "4:4": true, "4:5": true,
}

func sgrLen(s string) (int, error) {
	end := strings.IndexByte(s, 'm')
	if end < 0 {
		return 0, fmt.Errorf("sgr without m")
	}
	params := s[2:end]
	for _, c := range params {
		if !(c >= '0' && c <= '9') && c != ';' && c != ':' {
			return 0, fmt.Errorf("sgr with %q", c)
		}
	}
	parts := strings.Split(params, ";")
	if parts[0] != "0" {
		return 0, fmt.Errorf("sgr does not start with 0")
	}
	for i := 1; i < len(parts); {
		p := parts[i]
		switch {
		case simpleAttrs[p]:
			i++
		case len(p) == 2 && (p[0] == '3' || p[0] == '4' || p[0] == '9') && p[1] >= '0' && p[1] <= '7':
			i++
		case len(p) == 3 && p[:2] == "10" && p[2] >= '0' && p[2] <= '7':
			i++
		case p == "38" || p == "48" || p == "58":
			if i+1 >= len(parts) {
				return 0, fmt.Errorf("colour %s without form", p)
			}
			want := 0
			switch parts[i+1] {
			case "5":
				want = 1
			case "2":
				want = 3
			default:
				return 0, fmt.Errorf("colour %s with form %q", p, parts[i+1])
			}
			if i+2+want > len(parts) {
				return 0, fmt.Errorf("colour %s cut short", p)
			}
			for _, n := range parts[i+2 : i+2+want] {
				if len(n) < 1 || len(n) > 3 {
					return 0, fmt.Errorf("colour value %q", n)
				}
				if v, err := strconv.Atoi(n); err != nil || v > 255 {
					return 0, fmt.Errorf("colour value %q", n)
				}
			}
			i += 2 + want
		default:
			return 0, fmt.Errorf("attribute %q", p)
		}
	}
	return end + 1, nil
}

func TestAnAiLaunchIsCheckedBeforeAnythingIsLookedUp(t *testing.T) {
	const conv = "6f1c2b9e-3d4a-4f5b-8c6d-7e8f9a0b1c2d"
	cases := []struct {
		name string
		q    AILaunch
		ok   bool
	}{
		{"a tab from outside devtools", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab}, true},
		{"a tab from a pane", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab, Pane: "p1"}, true},
		{"a split from a pane", AILaunch{Dir: "/d", ID: conv, Placement: PlacementSplit, Pane: "p1"}, true},
		{"a split without a pane", AILaunch{Dir: "/d", ID: conv, Placement: PlacementSplit}, false},
		{"no placement", AILaunch{Dir: "/d", ID: conv}, false},
		{"a placement of another word", AILaunch{Dir: "/d", ID: conv, Placement: "window"}, false},
		{"a placement in capitals", AILaunch{Dir: "/d", ID: conv, Placement: "Tab"}, false},
		{"no dir", AILaunch{ID: conv, Placement: PlacementTab}, false},
		{"a relative dir", AILaunch{Dir: "dev/shop", ID: conv, Placement: PlacementTab}, false},
		{"no conversation", AILaunch{Dir: "/d", Placement: PlacementTab}, false},
		{"the caller's search path", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab, Path: "/home/me/.local/bin:/usr/bin"}, true},
		{"a search path of 64 KiB", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab, Path: strings.Repeat("/", MaxLaunchPath)}, true},
		{"a search path longer than 64 KiB", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab, Path: strings.Repeat("/", MaxLaunchPath+1)}, false},
		{"a search path with a NUL", AILaunch{Dir: "/d", ID: conv, Placement: PlacementTab, Path: "/usr/bin\x00/bin"}, false},
	}
	for _, tc := range cases {
		err := tc.q.Check()
		if (err == nil) != tc.ok {
			t.Errorf("%s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}
}

// aiSearchResultExample is the result of ok-ai.search: a devtools
// conversation that ran on both harnesses and was spawned by another, and
// a Claude Code session found by its text, the page cut with a next, and
// the notice that Codex was not asked.
func aiSearchResultExample() *AISearchResult {
	return &AISearchResult{
		Machine: "desktop",
		Conversations: []AIConversation{
			{
				Ref: "devtools:6f1c2b9e-3d4a-4f5b-8c6d-7e8f9a0b1c2d", Harnesses: []string{"claude", "codex"},
				Title: "Fix the parser", Snippet: "the quokka fixture is missing a field",
				Cwd: "/home/me/dev/shop/main", Worktree: "shop/main", Updated: "2026-12-01T09:04:00.123456789Z",
				Parent: "devtools:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b", Live: true, Status: "working",
			},
			{
				Ref: "claude:3d4a6f1c-2b9e-4f5b-8c6d-7e8f9a0b1c2d", Harnesses: []string{"claude"},
				Title: "Why does the test fail?", Snippet: "The quokka fixture",
				Cwd: "/home/me/notes", Updated: "2026-12-01T09:01:00Z",
			},
		},
		Next:    "eyJ1IjoxNzk2MTE1NjYwMDAwMDAwMDAwLCJyIjoiY2xhdWRlOjNkNGE2ZjFjIn0",
		Notices: []AINotice{{Source: "codex", Kind: "skipped"}},
	}
}

// aiSearchExamples are the wire examples of ai.search, written from their
// structs: the request, its ok, and a welcome that offers it.
func aiSearchExamples() map[string]Msg {
	return map[string]Msg{
		"ai.search.json": Request(22, AISearch{
			Text: "quokka fixture", Harness: AIHarnessClaude, Limit: 20,
			Cursor: "eyJ1IjoxNzk2MTE1NjYwMDAwMDAwMDAwLCJyIjoiY2xhdWRlOjNkNGE2ZjFjIn0",
		}),
		"ok-ai.search.json": OKReply(22, aiSearchResultExample()),
		"welcome-ai-index.json": Request(0, Welcome{
			Gen: 1, Version: "0.1.0+6ee3170", Caps: []string{"stateget", "tree", "update", "zoom", "ai-launch", "ai-index"},
			Boot: "b3f1c2", Host: "desktop", Pid: 4242, Client: "c8", Clients: 1, AIState: "/home/me/.local/state/devtools/ai",
		}),
	}
}

// TestTheAISearchExamplesAreWrittenFromTheirStructs: the wire examples of
// ai.search are the structs' encodings, one line each, and go test -update
// writes them; TestWireExamplesDecode round-trips them as every example.
func TestTheAISearchExamplesAreWrittenFromTheirStructs(t *testing.T) {
	for name, m := range aiSearchExamples() {
		path := filepath.Join("testdata", "wire", name)
		got := string(m.Body) + "\n"
		if golden.Updating() {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -update to write it); got:\n%s", err, got)
		}
		if string(want) != got {
			t.Errorf("%s holds\n  %s\nthe struct encodes as\n  %s", path, want, got)
		}
	}
}

func TestAISearchCheckRefusesEachBadField(t *testing.T) {
	cases := []struct {
		name string
		q    AISearch
		ok   bool
	}{
		{"the first page of everything", AISearch{}, true},
		{"a text search of one harness", AISearch{Text: "quokka", Harness: AIHarnessClaude, Limit: 20}, true},
		{"live conversations of codex", AISearch{Harness: AIHarnessCodex, LiveOnly: true}, true},
		{"a text of 1 KiB", AISearch{Text: strings.Repeat("a", MaxAISearchText)}, true},
		{"a text longer than 1 KiB", AISearch{Text: strings.Repeat("a", MaxAISearchText+1)}, false},
		{"a text with a NUL", AISearch{Text: "a\x00b"}, false},
		{"a limit of 1", AISearch{Limit: 1}, true},
		{"a limit of 50", AISearch{Limit: MaxAISearchLimit}, true},
		{"a limit of 51", AISearch{Limit: MaxAISearchLimit + 1}, false},
		{"a negative limit", AISearch{Limit: -1}, false},
		{"a cursor of 1 KiB", AISearch{Cursor: strings.Repeat("c", MaxAISearchCursor)}, true},
		{"a cursor longer than 1 KiB", AISearch{Cursor: strings.Repeat("c", MaxAISearchCursor+1)}, false},
		{"a cursor with a NUL", AISearch{Cursor: "c\x00"}, false},
		{"a harness of another name", AISearch{Harness: "gemini"}, false},
		{"a harness in capitals", AISearch{Harness: "Claude"}, false},
		{"a harness with a NUL", AISearch{Harness: "claude\x00"}, false},
	}
	for _, tc := range cases {
		err := tc.q.Check()
		if (err == nil) != tc.ok {
			t.Errorf("%s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}
	if got := (AISearch{}).PageLimit(); got != DefaultAISearchLimit {
		t.Errorf("a limit of 0 pages by %d, want %d", got, DefaultAISearchLimit)
	}
	if got := (AISearch{Limit: 7}).PageLimit(); got != 7 {
		t.Errorf("a limit of 7 pages by %d", got)
	}
}

// aiHostConversation is the conversation of the examples of ai.host.
const aiHostConversation = "3d4a6f1c-8b2e-4c7a-9f10-2b5e6d7c8a90"

// aiHostExamples are the wire examples of ai.host, written from their
// structs: the request, a snapshot that carries a host, and a delta that
// puts one host and deletes another.
func aiHostExamples() map[string]Msg {
	host := AIHost{
		Conversation: aiHostConversation, Title: "fix the flaky test", Cwd: "/home/me/dev/devtools/main",
		Harness: AIHarnessClaude, Status: StatusWorking, Since: 1795000006000,
	}
	return map[string]Msg{
		"ai.host.json": Request(23, AIHostReport{
			ID: host.Conversation, Title: host.Title, Cwd: host.Cwd,
			Harness: host.Harness, Status: host.Status, Since: host.Since, Pid: 48213,
		}),
		"state.snapshot-hosts.json": Request(0, Snapshot{
			Rev:      44,
			Sessions: []Session{{ID: "s4", Dir: "/home/me/dev/devtools/main", Label: "devtools-main", Tabs: []string{"t17"}, Current: "t17"}},
			Tabs:     []Tab{{ID: "t17", Session: "s4", Index: 1, Panes: []string{"p52"}, Focused: "p52", Layout: Node{Pane: "p52"}}},
			Panes:    []Pane{{ID: "p52", Tab: "t17", Session: "s4", State: PaneRunning, Cwd: "/home/me/dev/devtools/main", Program: "zsh"}},
			Agents:   []Agent{},
			Hosts:    []AIHost{host},
		}),
		"state.delta-aihost.json": Request(0, Delta{Rev: 45, Changes: []Change{
			Put(AIHost{
				Conversation: aiHostConversation, Title: "fix the flaky test", Cwd: "/home/me/dev/devtools/main",
				Harness: AIHarnessCodex, Status: StatusBlocked, Since: 1795000007000,
			}),
			Del(KindAIHost, "7c1e2d3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"),
		}}),
	}
}

// TestTheAIHostExamplesAreWrittenFromTheirStructs: the wire examples of
// ai.host and of the hosts in the state are the structs' encodings, one
// line each, and go test -update writes them; TestWireExamplesDecode
// round-trips them as every example.
func TestTheAIHostExamplesAreWrittenFromTheirStructs(t *testing.T) {
	for name, m := range aiHostExamples() {
		path := filepath.Join("testdata", "wire", name)
		got := string(m.Body) + "\n"
		if golden.Updating() {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -update to write it); got:\n%s", err, got)
		}
		if string(want) != got {
			t.Errorf("%s holds\n  %s\nthe struct encodes as\n  %s", path, want, got)
		}
	}
}

func TestAiHostCheckRefusesEachBadField(t *testing.T) {
	good := AIHostReport{ID: aiHostConversation, Title: "t", Cwd: "/home/me", Harness: AIHarnessClaude, Status: StatusIdle, Since: 1, Pid: 7}
	with := func(f func(*AIHostReport)) AIHostReport {
		q := good
		f(&q)
		return q
	}
	cases := []struct {
		name string
		q    AIHostReport
		ok   bool
	}{
		{"a host that is idle", good, true},
		{"a host that works", with(func(q *AIHostReport) { q.Status = StatusWorking }), true},
		{"a host whose question waits", with(func(q *AIHostReport) { q.Status = StatusBlocked }), true},
		{"a host without a title, a since or a pid", with(func(q *AIHostReport) { q.Title, q.Since, q.Pid = "", 0, 0 }), true},
		{"a title of 256 bytes", with(func(q *AIHostReport) { q.Title = strings.Repeat("t", MaxAIHostTitle) }), true},
		{"a cwd of 4 KiB", with(func(q *AIHostReport) { q.Cwd = "/" + strings.Repeat("d", MaxAIPath-1) }), true},
		{"no conversation", with(func(q *AIHostReport) { q.ID = "" }), false},
		{"no cwd", with(func(q *AIHostReport) { q.Cwd = "" }), false},
		{"a relative cwd", with(func(q *AIHostReport) { q.Cwd = "dev/devtools" }), false},
		{"a cwd longer than 4 KiB", with(func(q *AIHostReport) { q.Cwd = "/" + strings.Repeat("d", MaxAIPath) }), false},
		{"a cwd with a NUL", with(func(q *AIHostReport) { q.Cwd = "/home/\x00me" }), false},
		{"a title longer than 256 bytes", with(func(q *AIHostReport) { q.Title = strings.Repeat("t", MaxAIHostTitle+1) }), false},
		{"a harness longer than 32 bytes", with(func(q *AIHostReport) { q.Harness = strings.Repeat("h", MaxAIHostHarness+1) }), false},
		{"a harness with a NUL", with(func(q *AIHostReport) { q.Harness = "claude\x00" }), false},
		{"a status of done", with(func(q *AIHostReport) { q.Status = StatusDone }), false},
		{"no status", with(func(q *AIHostReport) { q.Status = "" }), false},
		{"a status in capitals", with(func(q *AIHostReport) { q.Status = "Working" }), false},
		{"a negative since", with(func(q *AIHostReport) { q.Since = -1 }), false},
		{"a negative pid", with(func(q *AIHostReport) { q.Pid = -1 }), false},
	}
	for _, tc := range cases {
		err := tc.q.Check()
		if (err == nil) != tc.ok {
			t.Errorf("%s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}
}

func TestTypesAreSorted(t *testing.T) {
	ts := Types()
	if !sort.StringsAreSorted(ts) {
		t.Fatalf("Types() not sorted: %v", ts)
	}
}

// graphicsExamples are the wire examples of the pane images, written from
// their structs: a whole image in one chunk, a chunk from the middle of a
// larger one, its placements, a delete and a window's resend.
func graphicsExamples() map[string]Msg {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")
	return map[string]Msg{
		"image.put.json": Request(0, ImagePut{
			Pane: "p3", ID: 7, Gen: 12, Format: ImagePNG, Size: len(png), Data: png,
		}),
		"image.put-chunk.json": Request(0, ImagePut{
			Pane: "p3", ID: 8, Gen: 15, Format: ImageRGBA, Width: 800, Height: 600, Compressed: true,
			Size: 1500000, Off: MaxImageChunk, Data: []byte{0x78, 0x9c, 0x63, 0x60}, More: true,
		}),
		"image.put-png-zlib.json": Request(0, ImagePut{
			Pane: "p3", ID: 9, Gen: 16, Format: ImagePNG, Compressed: true, PNGSize: 5321,
			Size: 4, Data: []byte{0x78, 0x9c, 0x63, 0x60},
		}),
		"image.place.json": Request(0, ImagePlace{Pane: "p3", ID: 7, Placements: []ImagePlacement{
			{ID: 0, Cols: 40, Rows: 12}, {ID: 2, Cols: 10, Rows: 0},
		}}),
		"image.del.json":    Request(0, ImageDel{Pane: "p3", ID: 7}),
		"image.resend.json": Request(0, ImageResend{}),
	}
}

// TestTheGraphicsExamplesAreWrittenFromTheirStructs: the wire examples of
// the pane images are the structs' encodings, one line each, and go test
// -update writes them; TestWireExamplesDecode round-trips them as every
// example, and each one passes its Check.
func TestTheGraphicsExamplesAreWrittenFromTheirStructs(t *testing.T) {
	for name, m := range graphicsExamples() {
		path := filepath.Join("testdata", "wire", name)
		got := string(m.Body) + "\n"
		v, _ := NewMessage(m.T)
		if err := m.Decode(v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c, ok := v.(interface{ Check() error }); ok {
			if err := c.Check(); err != nil {
				t.Errorf("%s does not pass its Check: %v", name, err)
			}
		}
		if golden.Updating() {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -update to write it); got:\n%s", err, got)
		}
		if string(want) != got {
			t.Errorf("%s holds\n  %s\nthe struct encodes as\n  %s", path, want, got)
		}
	}
}

// TestAnImageChunkOfMaxImageChunkStaysUnderTheMessageLimit: the largest
// chunk, in base64 with every other field at its longest, frames.
func TestAnImageChunkOfMaxImageChunkStaysUnderTheMessageLimit(t *testing.T) {
	q := ImagePut{
		Pane: strings.Repeat("p", MaxImagePane), ID: 1<<32 - 1, Gen: 1<<64 - 1, Format: ImageRGBA,
		Width: MaxImageSide, Height: MaxImageSide, Compressed: true, Size: MaxImage,
		Off: MaxImage - MaxImageChunk, Data: bytes.Repeat([]byte{0xff}, MaxImageChunk),
	}
	if err := q.Check(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteMsg(&buf, Encode(q)); err != nil {
		t.Fatalf("the largest chunk does not frame: %v", err)
	}
	if n := buf.Len(); n > MaxMessage/2 {
		t.Errorf("the largest chunk is %d bytes framed, more than half of MaxMessage", n)
	}
}

func TestImageMessageChecksRefuseEachBadField(t *testing.T) {
	good := ImagePut{Pane: "p3", ID: 7, Gen: 1, Format: ImagePNG, Size: 10, Data: make([]byte, 10)}
	put := func(f func(*ImagePut)) ImagePut {
		q := good
		f(&q)
		return q
	}
	puts := []struct {
		name string
		q    ImagePut
		ok   bool
	}{
		{"a whole image in one chunk", good, true},
		{"the first of two chunks", put(func(q *ImagePut) { q.Data, q.More = make([]byte, 6), true }), true},
		{"the last of two chunks", put(func(q *ImagePut) { q.Off, q.Data = 6, make([]byte, 4) }), true},
		{"pixels of three bytes with a size", put(func(q *ImagePut) { q.Format, q.Width, q.Height = ImageRGB, 10000, 1 }), true},
		{"pixels of four bytes, compressed", put(func(q *ImagePut) { q.Format, q.Compressed = ImageRGBA, true }), true},
		{"a compressed PNG with its size inflated", put(func(q *ImagePut) { q.Compressed, q.PNGSize = true, MaxImage }), true},
		{"a chunk of 1 MiB of an image of 32 MiB", put(func(q *ImagePut) {
			q.Size, q.Off, q.Data, q.More = MaxImage, MaxImage-2*MaxImageChunk, make([]byte, MaxImageChunk), true
		}), true},
		{"no pane", put(func(q *ImagePut) { q.Pane = "" }), false},
		{"a pane id longer than 64 bytes", put(func(q *ImagePut) { q.Pane = strings.Repeat("p", MaxImagePane+1) }), false},
		{"no id", put(func(q *ImagePut) { q.ID = 0 }), false},
		{"no gen", put(func(q *ImagePut) { q.Gen = 0 }), false},
		{"a format of kitty that is not taken", put(func(q *ImagePut) { q.Format = 0 }), false},
		{"a format of 99", put(func(q *ImagePut) { q.Format = 99 }), false},
		{"a width above 10000", put(func(q *ImagePut) { q.Width = MaxImageSide + 1 }), false},
		{"a height above 10000", put(func(q *ImagePut) { q.Height = MaxImageSide + 1 }), false},
		{"a PNG size above 32 MiB", put(func(q *ImagePut) { q.Compressed, q.PNGSize = true, MaxImage+1 }), false},
		{"a PNG size of a PNG not compressed", put(func(q *ImagePut) { q.PNGSize = 100 }), false},
		{"a PNG size of compressed pixels", put(func(q *ImagePut) { q.Format, q.Compressed, q.PNGSize = ImageRGBA, true, 100 }), false},
		{"a size of 0", put(func(q *ImagePut) { q.Size, q.Data = 0, nil }), false},
		{"a negative size", put(func(q *ImagePut) { q.Size = -1 }), false},
		{"a size above 32 MiB", put(func(q *ImagePut) { q.Size, q.More = MaxImage+1, true }), false},
		{"no data", put(func(q *ImagePut) { q.Data, q.More = nil, true }), false},
		{"data above 1 MiB", put(func(q *ImagePut) { q.Size, q.Data = MaxImageChunk+1, make([]byte, MaxImageChunk+1) }), false},
		{"a negative offset", put(func(q *ImagePut) { q.Off = -1 }), false},
		{"data past the size", put(func(q *ImagePut) { q.Off = 1 }), false},
		{"more on the last chunk", put(func(q *ImagePut) { q.More = true }), false},
		{"no more with bytes left", put(func(q *ImagePut) { q.Data = make([]byte, 6) }), false},
	}
	for _, tc := range puts {
		if err := tc.q.Check(); (err == nil) != tc.ok {
			t.Errorf("image.put, %s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}

	many := make([]ImagePlacement, MaxImagePlacements+1)
	places := []struct {
		name string
		q    ImagePlace
		ok   bool
	}{
		{"no placement", ImagePlace{Pane: "p3", ID: 7}, true},
		{"64 placements", ImagePlace{Pane: "p3", ID: 7, Placements: many[:MaxImagePlacements]}, true},
		{"a placement of the largest pane", ImagePlace{Pane: "p3", ID: 7, Placements: []ImagePlacement{{ID: 3, Cols: MaxCols, Rows: MaxRows}}}, true},
		{"65 placements", ImagePlace{Pane: "p3", ID: 7, Placements: many}, false},
		{"no pane", ImagePlace{ID: 7}, false},
		{"no id", ImagePlace{Pane: "p3"}, false},
		{"a placement wider than 1000 cells", ImagePlace{Pane: "p3", ID: 7, Placements: []ImagePlacement{{Cols: MaxCols + 1}}}, false},
		{"a placement taller than 500 cells", ImagePlace{Pane: "p3", ID: 7, Placements: []ImagePlacement{{Rows: MaxRows + 1}}}, false},
		{"a negative side", ImagePlace{Pane: "p3", ID: 7, Placements: []ImagePlacement{{Cols: -1}}}, false},
	}
	for _, tc := range places {
		if err := tc.q.Check(); (err == nil) != tc.ok {
			t.Errorf("image.place, %s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}

	dels := []struct {
		name string
		q    ImageDel
		ok   bool
	}{
		{"an image of a pane", ImageDel{Pane: "p3", ID: 7}, true},
		{"no pane", ImageDel{ID: 7}, false},
		{"no id", ImageDel{Pane: "p3"}, false},
		{"a pane id longer than 64 bytes", ImageDel{Pane: strings.Repeat("p", MaxImagePane+1), ID: 7}, false},
	}
	for _, tc := range dels {
		if err := tc.q.Check(); (err == nil) != tc.ok {
			t.Errorf("image.del, %s: Check() = %v, want ok %t", tc.name, err, tc.ok)
		}
	}
}
