package index

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/proto"
)

// noControl reports whether s is valid UTF-8 without a control character.
func noControl(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func TestToWireCutsLongFieldsAndStripsControlCharacters(t *testing.T) {
	id, parent := store.NewID(), store.NewID()
	at := time.Date(2026, 12, 1, 9, 4, 0, 123456789, time.FixedZone("CET", 3600))
	long := func(n int) string { return strings.Repeat("é", n) } // two bytes a rune
	res := Results{
		Items: []Result{
			{
				Ref: Ref{SourceDevtools, id}, Harnesses: []harness.Name{harness.Claude, harness.Codex},
				Title: "Fix\x1b[31m the\nparser\x07", Snippet: "a\tquokka\x00 fixture\u0085",
				Cwd: "/home/me/\x1bdev", Worktree: "shop/main", Updated: at,
				Parent: Ref{SourceDevtools, parent}, Live: true, Status: "working",
			},
			{
				Ref: Ref{SourceClaude, "s1"}, Harnesses: []harness.Name{harness.Claude},
				Title: long(proto.MaxAITitle), Snippet: long(proto.MaxAISnippet),
				Cwd: "/" + long(proto.MaxAIPath), Worktree: long(proto.MaxAIPath), Updated: at.Add(-time.Hour),
			},
		},
		Next:    "next",
		Notices: []Notice{{Source: SourceClaude, Kind: NoticeCut, Detail: "more than\n9 sessions"}},
	}
	out := ToWire(res, "desk\x1btop")

	if out.Machine != "desktop" || out.Next != "next" || len(out.Conversations) != 2 {
		t.Fatalf("the result is %+v", out)
	}
	c := out.Conversations[0]
	want := proto.AIConversation{
		Ref: "devtools:" + id, Harnesses: []string{"claude", "codex"},
		Title: "Fix[31m the parser", Snippet: "a quokka fixture",
		Cwd: "/home/me/dev", Worktree: "shop/main", Updated: "2026-12-01T08:04:00.123456789Z",
		Parent: "devtools:" + parent, Live: true, Status: "working",
	}
	if !sameConversation(c, want) {
		t.Errorf("the first conversation is\n  %+v\nwant\n  %+v", c, want)
	}
	c = out.Conversations[1]
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"title", c.Title, proto.MaxAITitle},
		{"snippet", c.Snippet, proto.MaxAISnippet},
		{"cwd", c.Cwd, proto.MaxAIPath},
		{"worktree", c.Worktree, proto.MaxAIPath},
	} {
		if len(f.value) > f.max || len(f.value) < f.max-1 || !utf8.ValidString(f.value) {
			t.Errorf("the %s of %d bytes is cut to %d, want at most %d on a rune boundary", f.name, len(f.value)+1, len(f.value), f.max)
		}
	}
	if c.Parent != "" || c.Status != "" || c.Live || !slices.Equal(c.Harnesses, []string{"claude"}) {
		t.Errorf("the second conversation is %+v", c)
	}
	if n := out.Notices; len(n) != 1 || n[0] != (proto.AINotice{Source: "claude", Kind: "cut", Detail: "more than 9 sessions"}) {
		t.Errorf("the notices are %+v", n)
	}
	for _, c := range out.Conversations {
		for _, s := range []string{c.Title, c.Snippet, c.Cwd, c.Worktree, c.Status} {
			if !noControl(s) {
				t.Errorf("a field holds a control character: %q", s)
			}
		}
	}

	// A page whose encoding would pass the bound keeps the conversations
	// that fit, and its next goes on after the last one kept.
	var big Results
	for i := range MaxLimit {
		big.Items = append(big.Items, Result{
			Ref: Ref{SourceClaude, "s" + string(rune('a'+i%26)) + strings.Repeat("x", i)}, Harnesses: []harness.Name{harness.Claude},
			Title: strings.Repeat("<", proto.MaxAITitle), Snippet: strings.Repeat("<", proto.MaxAISnippet),
			Cwd: "/" + strings.Repeat("<", proto.MaxAIPath-1), Worktree: strings.Repeat("<", proto.MaxAIPath),
			Updated: at.Add(-time.Duration(i) * time.Minute),
		})
	}
	out = ToWire(big, "desktop")
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > proto.MaxAISearchResult || len(out.Conversations) == 0 || len(out.Conversations) == MaxLimit {
		t.Fatalf("a page of %d conversations encodes to %d bytes with %d of them, want at most %d bytes and some left out",
			MaxLimit, len(b), len(out.Conversations), proto.MaxAISearchResult)
	}
	last := big.Items[len(out.Conversations)-1]
	p, err := decodeCursor(out.Next)
	if err != nil || p.Ref != last.Ref.String() || p.Updated != last.Updated.UnixNano() {
		t.Fatalf("the next of the cut page is %+v, %v; want the position of %s", p, err, last.Ref)
	}
}

// sameConversation compares two conversations, field by field.
func sameConversation(a, b proto.AIConversation) bool {
	return reflect.DeepEqual(a, b)
}

func TestFromWireDropsItemsWithBadRefsOrTimesAndLabelsTheRest(t *testing.T) {
	id, parent, other := store.NewID(), store.NewID(), store.NewID()
	in := proto.AISearchResult{
		Machine: "what it calls itself",
		Conversations: []proto.AIConversation{
			{Ref: "devtools:" + id, Harnesses: []string{"claude", "gemini", "codex"}, Title: "Fix\x1b[31m the\nparser",
				Cwd: "/home/me/dev", Worktree: "shop/main", Updated: "2026-12-01T09:04:00.123456789Z",
				Parent: "devtools:" + parent, Live: true, Status: "working"},
			{Ref: "nowhere:x", Updated: "2026-12-01T09:03:00Z"},
			{Ref: "claude:../../etc/passwd", Updated: "2026-12-01T09:03:00Z"},
			{Ref: "", Updated: "2026-12-01T09:03:00Z"},
			// A session of Claude Code or a thread of Codex, as a machine
			// of an older devtools lists them, is no conversation.
			{Ref: "claude:" + store.NewID(), Harnesses: []string{"claude"}, Updated: "2026-12-01T09:03:00Z"},
			{Ref: "codex:019b-thread_1", Harnesses: []string{"codex"}, Updated: "2026-12-01T09:03:00Z"},
			{Ref: "devtools:" + store.NewID(), Updated: "yesterday"},
			{Ref: "devtools:" + store.NewID(), Updated: ""},
			{Ref: other, Harnesses: []string{"claude"}, Title: strings.Repeat("t", 2*proto.MaxAITitle),
				Updated: "2026-12-01T09:02:00+01:00", Parent: "not a ref"},
		},
		Next:    "more",
		Notices: []proto.AINotice{{Source: "codex", Kind: "skipped"}, {Source: "claude", Kind: "cut", Detail: "a\x1b]0;x\x07b"}},
	}
	out := FromWire(in, "laptop")

	if got, want := len(out.Items), 2; got != want {
		t.Fatalf("FromWire kept %d conversations, want %d: %+v", got, want, out.Items)
	}
	r := out.Items[0]
	want := Result{
		Ref: Ref{SourceDevtools, id}, Harnesses: []harness.Name{harness.Claude, harness.Codex},
		Title: "Fix[31m the parser", Cwd: "/home/me/dev", Worktree: "shop/main",
		Updated: time.Date(2026, 12, 1, 9, 4, 0, 123456789, time.UTC),
		Parent:  Ref{SourceDevtools, parent}, Live: true, Status: "working", Machine: "laptop", Remote: true,
	}
	if !sameResult(r, want) {
		t.Errorf("the first result is\n  %+v\nwant\n  %+v", r, want)
	}
	r = out.Items[1]
	if r.Ref != (Ref{SourceDevtools, other}) || !r.Parent.IsZero() || len(r.Title) != proto.MaxAITitle || r.Machine != "laptop" || !r.Remote ||
		!r.Updated.Equal(time.Date(2026, 12, 1, 8, 2, 0, 0, time.UTC)) {
		t.Errorf("the second result is %+v", r)
	}
	if out.Next != "more" {
		t.Errorf("the next is %q", out.Next)
	}
	wantNotices := []Notice{{Source: SourceCodex, Kind: NoticeSkipped}, {Source: SourceClaude, Kind: NoticeCut, Detail: "a]0;xb"}}
	if !slices.Equal(out.Notices, wantNotices) {
		t.Errorf("the notices are %+v, want %+v", out.Notices, wantNotices)
	}

	// What ToWire writes, FromWire reads back, under the caller's label.
	back := FromWire(ToWire(Results{Items: []Result{want}}, "desktop"), "desktop-label")
	want.Machine = "desktop-label"
	if len(back.Items) != 1 || !sameResult(back.Items[0], want) {
		t.Errorf("a round trip gives %+v, want %+v", back.Items, want)
	}
}

// sameResult compares two results, their times by instant.
func sameResult(a, b Result) bool {
	if !a.Updated.Equal(b.Updated) {
		return false
	}
	a.Updated, b.Updated = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

func TestToWireMeasuresACutPageWithTheNextItAdds(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// Conversations of escaped titles, snippets and directories, with a
	// worktree of one byte to pad: the page is the last of its listing,
	// so it comes without a next.
	var res Results
	for i := range MaxLimit {
		res.Items = append(res.Items, Result{
			Ref: Ref{SourceClaude, fmt.Sprintf("s%02d", i)}, Harnesses: []harness.Name{harness.Claude},
			Title: strings.Repeat("<", proto.MaxAITitle), Snippet: strings.Repeat("<", proto.MaxAISnippet),
			Cwd: "/" + strings.Repeat("<", proto.MaxAIPath-1), Worktree: "a",
			Updated: at.Add(-time.Duration(i) * time.Minute),
		})
	}
	// k conversations fit without a next and k+1 do not; the worktrees
	// of the first k are padded until those k fill the bound exactly. A
	// size is that of the encoding uncut, every conversation as ToWire
	// writes it.
	size := func(k int) int {
		out := ToWire(Results{Items: res.Items[:1]}, "desktop")
		out.Conversations = nil
		for _, r := range res.Items[:k] {
			out.Conversations = append(out.Conversations, ToWire(Results{Items: []Result{r}}, "desktop").Conversations[0])
		}
		return wireSize(out)
	}
	k := 1
	for size(k+1) <= proto.MaxAISearchResult {
		k++
	}
	pad := proto.MaxAISearchResult - size(k)
	for i := 0; pad > 0; i++ {
		n := min(pad, proto.MaxAIPath-1)
		res.Items[i].Worktree += strings.Repeat("a", n)
		pad -= n
	}
	if got := size(k); got != proto.MaxAISearchResult {
		t.Fatalf("the test pads %d conversations to %d bytes, want %d", k, got, proto.MaxAISearchResult)
	}

	out := ToWire(Results{Items: res.Items[:k+1]}, "desktop")
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > proto.MaxAISearchResult {
		t.Fatalf("a page cut to %d conversations encodes with its next to %d bytes, over the bound of %d", len(out.Conversations), len(b), proto.MaxAISearchResult)
	}
	if len(out.Conversations) == 0 || len(out.Conversations) >= k {
		t.Fatalf("the cut page keeps %d conversations, want fewer than %d", len(out.Conversations), k)
	}
	last := res.Items[len(out.Conversations)-1]
	if p, err := decodeCursor(out.Next); err != nil || p.Ref != last.Ref.String() || p.Updated != last.Updated.UnixNano() {
		t.Fatalf("the next of the cut page is %+v, %v; want the position of %s", p, err, last.Ref)
	}
}

func TestFromWireDropsTimesACursorCannotHold(t *testing.T) {
	// Conversations named for the test, and the name of each id.
	ids, names := map[string]string{}, map[string]string{}
	for _, n := range []string{"late", "early", "last", "first", "now", "here"} {
		ids[n] = store.NewID()
		names[ids[n]] = n
	}
	in := proto.AISearchResult{Conversations: []proto.AIConversation{
		{Ref: "devtools:" + ids["late"], Updated: "2500-01-01T00:00:00Z"},
		{Ref: "devtools:" + ids["early"], Updated: "1600-01-01T00:00:00Z"},
		{Ref: "devtools:" + ids["last"], Updated: "2262-04-11T23:47:16.854775807Z"},
		{Ref: "devtools:" + ids["first"], Updated: "1677-09-21T00:12:43.145224192Z"},
		{Ref: "devtools:" + ids["now"], Updated: "2026-12-01T09:00:00Z"},
	}}
	var got []string
	for _, r := range FromWire(in, "laptop").Items {
		got = append(got, names[r.Ref.ID])
	}
	if want := []string{"last", "first", "now"}; !slices.Equal(got, want) {
		t.Fatalf("FromWire keeps %v, want %v", got, want)
	}

	// Kept, a time of the year 2500 would sort before this machine's
	// result and give a cursor that wraps to before 1970, after which the
	// next page would leave this machine's result out.
	local := Results{Items: []Result{{Ref: Ref{SourceDevtools, ids["here"]}, Updated: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Machine: "desk"}}}
	remote := FromWire(proto.AISearchResult{Conversations: []proto.AIConversation{{Ref: "devtools:" + ids["late"], Updated: "2500-01-01T00:00:00Z"}}}, "laptop")
	var seen []string
	cursor := ""
	for range 3 {
		page := Merge(1, cursor, local, remote)
		for _, r := range page.Items {
			seen = append(seen, names[r.Ref.ID])
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if !slices.Equal(seen, []string{"here"}) {
		t.Fatalf("the pages of the merge hold %v, want this machine's result", seen)
	}
}
