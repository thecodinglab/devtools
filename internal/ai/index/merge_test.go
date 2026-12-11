package index

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// machinePages is a machine that answers the search of another: its
// results, and the page List gives of them for a cursor and a limit.
type machinePages struct {
	name  string
	items []Result
}

func (m machinePages) page(t *testing.T, cursor string, limit int) Results {
	t.Helper()
	after, err := decodeCursor(cursor)
	if err != nil {
		t.Fatalf("the cursor %q of a merge does not decode: %v", cursor, err)
	}
	items := slices.Clone(m.items)
	sortResults(items)
	return page(items, after, limit, nil)
}

// randomMachines makes n machines of random results: times drawn from a
// few minutes, to the nanosecond, so that many are equal within one
// machine and across machines; refs of every source, distinct across
// machines.
func randomMachines(rng *rand.Rand, n int) []machinePages {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	times := []time.Time{base, base.Add(time.Nanosecond), base.Add(time.Second), base.Add(time.Minute), base.Add(3 * time.Minute)}
	sources := []Source{SourceDevtools, SourceClaude, SourceCodex}
	var out []machinePages
	for m := range n {
		mp := machinePages{name: fmt.Sprintf("box%d", m)}
		for i := range rng.IntN(40) {
			src := sources[rng.IntN(len(sources))]
			id := fmt.Sprintf("m%d-%03d", m, i)
			if src == SourceDevtools {
				id = fmt.Sprintf("00000000-0000-4000-8000-%06d%06d", m, i)
			}
			at := times[rng.IntN(len(times))]
			if rng.IntN(3) == 0 {
				at = base.Add(time.Duration(rng.IntN(1000)) * time.Millisecond)
			}
			mp.items = append(mp.items, Result{
				Ref: Ref{Source: src, ID: id}, Harnesses: []harness.Name{harness.Claude},
				Updated: at, Machine: mp.name,
			})
		}
		out = append(out, mp)
	}
	return out
}

func TestMergingThePagesOfSeveralMachinesPagesLikeOneList(t *testing.T) {
	for seed := range uint64(200) {
		rng := rand.New(rand.NewPCG(seed, 7))
		machines := randomMachines(rng, 3)
		limit := 1 + rng.IntN(12)

		var union []Result
		for _, m := range machines {
			for _, r := range m.items {
				if r.Ref.Valid() != nil {
					t.Fatalf("seed %d: the test made an invalid ref %s", seed, r.Ref)
				}
				union = append(union, r)
			}
		}
		sortResults(union)

		// Page the merge with its own Next, and the union with List's
		// page: the same pages, every result once and in order.
		cursor, unionCursor := "", ""
		var merged []Result
		for round := 0; ; round++ {
			if round > len(union)+1 {
				t.Fatalf("seed %d: the merge does not end", seed)
			}
			var pages []Results
			for _, m := range machines {
				pages = append(pages, m.page(t, cursor, limit))
			}
			got := Merge(limit, cursor, pages...)
			after, _ := decodeCursor(unionCursor)
			want := page(union, after, limit, nil)
			if !slices.EqualFunc(got.Items, want.Items, func(a, b Result) bool { return a.Ref == b.Ref && a.Machine == b.Machine }) {
				t.Fatalf("seed %d, limit %d, page %d: the merge gives %v, the union %v", seed, limit, round, show(got.Items), show(want.Items))
			}
			if (got.Next == "") != (want.Next == "") {
				t.Fatalf("seed %d, page %d: the merge's next is %q, the union's %q", seed, round, got.Next, want.Next)
			}
			merged = append(merged, got.Items...)
			if got.Next == "" {
				break
			}
			cursor, unionCursor = got.Next, want.Next
		}
		if !slices.EqualFunc(merged, union, func(a, b Result) bool { return a.Ref == b.Ref && a.Machine == b.Machine }) {
			t.Fatalf("seed %d: the pages of the merge hold %v, the union %v", seed, show(merged), show(union))
		}
	}
}

func show(rs []Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, fmt.Sprintf("%s@%s/%d", r.Ref, r.Machine, r.Updated.UnixNano()%1e12))
	}
	return out
}

func TestAMergeNeverCutsBetweenTheSamePositionOnTwoMachines(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	r := func(id, machine string, ago time.Duration) Result {
		return Result{Ref: Ref{SourceClaude, id}, Updated: at.Add(-ago), Machine: machine}
	}
	// The same session, at the same time, on two machines (a shared
	// home), behind a newer one: the page ends before them.
	a := Results{Items: []Result{r("new", "a", 0), r("shared", "a", time.Minute)}}
	b := Results{Items: []Result{r("shared", "b", time.Minute), r("old", "b", time.Hour)}}
	got := Merge(2, "", a, b)
	if fmt.Sprint(show(got.Items)) != fmt.Sprint(show([]Result{r("new", "a", 0)})) || got.Next == "" {
		t.Fatalf("the first page is %v, next %q; want the newest alone and a next", show(got.Items), got.Next)
	}
	// From there both copies come on one page, and then the oldest.
	got = Merge(1, got.Next, a, b)
	if want := []Result{r("shared", "a", time.Minute), r("shared", "b", time.Minute)}; fmt.Sprint(show(got.Items)) != fmt.Sprint(show(want)) || got.Next == "" {
		t.Fatalf("the second page is %v, next %q; want both copies and a next", show(got.Items), got.Next)
	}
	got = Merge(1, got.Next, a, b)
	if want := []Result{r("old", "b", time.Hour)}; fmt.Sprint(show(got.Items)) != fmt.Sprint(show(want)) || got.Next != "" {
		t.Fatalf("the last page is %v, next %q", show(got.Items), got.Next)
	}
	// The notices of every page are kept, in the order of the pages.
	a.Notices = []Notice{{Source: SourceCodex, Kind: NoticeSkipped}}
	b.Notices = []Notice{{Source: SourceClaude, Kind: NoticeCut, Detail: "d"}}
	if got := Merge(0, "", a, b); !slices.Equal(got.Notices, append(slices.Clone(a.Notices), b.Notices...)) {
		t.Errorf("the notices are %+v", got.Notices)
	}
}

// wirePage is the page of m for cursor and limit as a caller on another
// machine reads it: through ToWire, which leaves out what passes the
// bound of the wire, and back through FromWire.
func (m machinePages) wirePage(t *testing.T, cursor string, limit int) Results {
	t.Helper()
	return FromWire(ToWire(m.page(t, cursor, limit), m.name), m.name)
}

func TestAMergeOfAPageTheWireCutSkipsNoneOfItsMachine(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// Every conversation of a holds its longest texts of characters that
	// JSON escapes, so that a page of 50 passes the bound of the wire and
	// is cut; b's seven are older than all of a's and small.
	a := machinePages{name: "a"}
	for i := range 50 {
		a.items = append(a.items, Result{
			Ref: Ref{SourceClaude, fmt.Sprintf("a%02d", i)}, Harnesses: []harness.Name{harness.Claude},
			Title: strings.Repeat("<", proto.MaxAITitle), Snippet: strings.Repeat("<", proto.MaxAISnippet),
			Cwd: "/" + strings.Repeat("<", proto.MaxAIPath-1), Worktree: strings.Repeat("<", proto.MaxAIPath),
			Updated: at.Add(-time.Duration(i) * time.Minute), Machine: "a",
		})
	}
	b := machinePages{name: "b"}
	for i := range 7 {
		b.items = append(b.items, Result{
			Ref: Ref{SourceClaude, fmt.Sprintf("b%02d", i)}, Harnesses: []harness.Name{harness.Claude},
			Updated: at.Add(-time.Hour - time.Duration(i)*time.Minute), Machine: "b",
		})
	}
	const limit = 50
	if first := a.wirePage(t, "", limit); len(first.Items) >= limit || first.Next == "" {
		t.Fatalf("the wire keeps %d of a's %d conversations, next %q; the test wants it to cut them", len(first.Items), limit, first.Next)
	}

	var got []string
	cursor := ""
	for round := 0; ; round++ {
		if round > len(a.items)+len(b.items) {
			t.Fatalf("the merge does not end; it gave %v", got)
		}
		page := Merge(limit, cursor, a.wirePage(t, cursor, limit), b.wirePage(t, cursor, limit))
		for _, r := range page.Items {
			got = append(got, r.Ref.ID)
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	var want []string
	for _, m := range []machinePages{a, b} {
		for _, r := range m.items {
			want = append(want, r.Ref.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the pages of the merge hold\n  %v\nwant every conversation once, newest first:\n  %v", got, want)
	}
}

func TestAMergeKeepsNothingAfterThePageOfAMachineThatHasMore(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	r := func(id, machine string, ago time.Duration) Result {
		return Result{Ref: Ref{SourceClaude, id}, Updated: at.Add(-ago), Machine: machine}
	}
	// a says it has more after its two; b's older one waits for the page
	// that a's next ones come on, and b's newer one is kept.
	a := Results{Items: []Result{r("a1", "a", 0), r("a2", "a", 2*time.Minute)}, Next: "more"}
	b := Results{Items: []Result{r("b1", "b", time.Minute), r("b2", "b", time.Hour)}}
	got := Merge(10, "", a, b)
	if want := []Result{r("a1", "a", 0), r("b1", "b", time.Minute), r("a2", "a", 2*time.Minute)}; fmt.Sprint(show(got.Items)) != fmt.Sprint(show(want)) || got.Next == "" {
		t.Fatalf("the page is %v, next %q; want %v and a next", show(got.Items), got.Next, show(want))
	}
	p, err := decodeCursor(got.Next)
	if err != nil || p.Ref != "claude:a2" {
		t.Fatalf("the next is %+v, %v; want the position of a2", p, err)
	}
	// A page that says it has more but holds nothing after the cursor
	// bounds nothing.
	empty := Results{Items: []Result{}, Next: "more"}
	if got := Merge(10, "", empty, b); len(got.Items) != 2 {
		t.Errorf("a merge with an empty page that has more gives %v", show(got.Items))
	}
}

func TestTheFirstMergeCutsAtExactlyItsLimit(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	r := func(id, machine string, ago time.Duration) Result {
		return Result{Ref: Ref{SourceClaude, id}, Updated: at.Add(-ago), Machine: machine, Remote: machine != "here"}
	}
	// The newest session of a home two machines share, the same on both:
	// a merge for paging keeps both copies on a page of one.
	here := Results{Items: []Result{r("shared", "here", 0), r("mine", "here", time.Minute), r("old", "here", time.Hour)}}
	there := Results{Items: []Result{r("shared", "there", 0), r("theirs", "there", 2*time.Minute)}}
	if paged := Merge(1, "", here, there); len(paged.Items) != 2 {
		t.Fatalf("the paging merge of one is %v, want both copies of the shared session", show(paged.Items))
	}
	for _, c := range []struct {
		limit int
		want  []Result
	}{
		{1, []Result{r("shared", "here", 0)}},
		// A tie farther down does not shorten the page.
		{2, []Result{r("shared", "here", 0), r("shared", "there", 0)}},
		{3, []Result{r("shared", "here", 0), r("shared", "there", 0), r("mine", "here", time.Minute)}},
	} {
		got, more := MergeFirst(c.limit, here, there)
		if fmt.Sprint(show(got.Items)) != fmt.Sprint(show(c.want)) || !more || got.Next != "" {
			t.Errorf("the first %d are %v, more %v, next %q; want %v and more", c.limit, show(got.Items), more, got.Next, show(c.want))
		}
	}
	got, more := MergeFirst(10, here, there)
	if len(got.Items) != 5 || more {
		t.Errorf("the first 10 are %v, more %v; want all five and no more", show(got.Items), more)
	}
	// A page that has more bounds the merge as it bounds Merge's, and
	// says there is more.
	cut := there
	cut.Next = "more"
	got, more = MergeFirst(10, here, cut)
	if want := []Result{r("shared", "here", 0), r("shared", "there", 0), r("mine", "here", time.Minute), r("theirs", "there", 2*time.Minute)}; fmt.Sprint(show(got.Items)) != fmt.Sprint(show(want)) || !more {
		t.Errorf("the first 10 with a page that has more are %v, more %v; want %v and more", show(got.Items), more, show(want))
	}
}

func TestAMergeKeepsAnotherMachinesCopyOfThisMachinesName(t *testing.T) {
	// A machine line may name a machine as this one is named: its copy of
	// a session is another machine's all the same, and comes after this
	// machine's.
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	local := Result{Ref: Ref{SourceClaude, "s"}, Updated: at, Machine: "studio"}
	remote := local
	remote.Remote = true
	for _, pages := range [][]Results{
		{{Items: []Result{local}}, {Items: []Result{remote}}},
		{{Items: []Result{remote}}, {Items: []Result{local}}},
	} {
		got := Merge(10, "", pages...)
		if len(got.Items) != 2 || got.Items[0].Remote || !got.Items[1].Remote {
			t.Errorf("the merge is %+v, want this machine's copy, then the other's", got.Items)
		}
		first, _ := MergeFirst(10, pages...)
		if len(first.Items) != 2 || first.Items[0].Remote || !first.Items[1].Remote {
			t.Errorf("the first merge is %+v, want this machine's copy, then the other's", first.Items)
		}
	}
	// A page that repeats a result still gives it once.
	if got := Merge(10, "", Results{Items: []Result{remote, remote}}); len(got.Items) != 1 {
		t.Errorf("a repeated result is merged %d times", len(got.Items))
	}
}
