package peers

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/index"
	"devtools/internal/proto"
	"devtools/internal/remote"
)

// conv is a conversation of an answer, ref and time given.
func conv(ref string, updated time.Time, title string) proto.AIConversation {
	return proto.AIConversation{
		Ref: ref, Harnesses: []string{"claude"}, Title: title, Cwd: "/home/u/dev/p/main",
		Updated: updated.UTC().Format(time.RFC3339Nano),
	}
}

// answering is a machine that answers every ai.search with the
// conversations, calling itself self.
func answering(t *testing.T, self string, convs ...proto.AIConversation) func(proto.Msg) []proto.Msg {
	return func(req proto.Msg) []proto.Msg {
		if req.T != proto.TypeAISearch || req.ID == 0 {
			t.Errorf("the machine was sent %s (id %d), not a request of ai.search", req.T, req.ID)
		}
		return []proto.Msg{proto.OKReply(req.ID, proto.AISearchResult{Machine: self, Conversations: convs})}
	}
}

var at = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

const (
	idA = "devtools:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"
	idB = "devtools:7d3f2a10-5b6c-4e8d-8f9a-0a1b2c3d4e5f"
	idC = "devtools:c4a9e6b2-1d7f-4a35-b8c0-9e8d7c6b5a43"
)

// byMachine returns the answer of machine.
func byMachine(t *testing.T, answers []Answer, machine string) Answer {
	t.Helper()
	for _, a := range answers {
		if a.Machine == machine {
			return a
		}
	}
	t.Fatalf("no answer of %s among %+v", machine, answers)
	return Answer{}
}

func refs(rs []index.Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Machine+" "+r.Ref.String())
	}
	return out
}

func TestTheAnswersOfEveryMachineComeBackLabelledWithItsConfiguredName(t *testing.T) {
	d := newDialer(t, map[string]peer{
		"macmini": {caps: []string{proto.CapStateGet, proto.CapAIIndex},
			answer: answering(t, "mini.local", conv(idA, at.Add(3*time.Minute), "Fix the parser"), conv(idB, at.Add(time.Minute), "Rename"))},
		"macbook": {caps: []string{proto.CapAIIndex},
			answer: answering(t, "macmini", conv(idC, at.Add(2*time.Minute), "Release"))},
	})
	q := proto.AISearch{Text: "parser", Harness: "claude", LiveOnly: true, Limit: 7}
	answers := Search(context.Background(), Options{Dialer: d, Machines: []string{"macmini", "macbook", "macmini"}, Login: true}, q)

	if len(answers) != 2 || answers[0].Machine != "macmini" || answers[1].Machine != "macbook" {
		t.Fatalf("the answers are %+v, want one of macmini and one of macbook, in the config's order", answers)
	}
	for _, a := range answers {
		if !a.Searched() || a.Skipped != "" {
			t.Errorf("%s was skipped: %s %q", a.Machine, a.Reason, a.Skipped)
		}
	}
	// Each result is labelled with the config's name, whatever the
	// machine calls itself (macbook says it is macmini).
	if got, want := refs(answers[0].Result.Items), []string{"macmini " + idA, "macmini " + idB}; !slices.Equal(got, want) {
		t.Errorf("macmini's results are %v, want %v", got, want)
	}
	if got, want := refs(answers[1].Result.Items), []string{"macbook " + idC}; !slices.Equal(got, want) {
		t.Errorf("macbook's results are %v, want %v", got, want)
	}
	if r := answers[0].Result.Items[0]; r.Title != "Fix the parser" || !r.Updated.Equal(at.Add(3*time.Minute)) {
		t.Errorf("the first result is %+v", r)
	}
	merged := index.Merge(10, "", answers[0].Result, answers[1].Result)
	if got, want := refs(merged.Items), []string{"macmini " + idA, "macbook " + idC, "macmini " + idB}; !slices.Equal(got, want) {
		t.Errorf("the merge is %v, want %v, newest first", got, want)
	}

	// Each machine was dialed once, as a person's search may log in, and
	// sent exactly the query.
	got := d.dialed()
	slices.SortFunc(got, func(a, b dial) int { return strings.Compare(a.machine, b.machine) })
	if want := []dial{{"macbook", true}, {"macmini", true}}; !slices.Equal(got, want) {
		t.Errorf("the dials are %+v, want %+v", got, want)
	}
	for _, l := range d.links {
		reqs := l.requests()
		if len(reqs) != 1 {
			t.Fatalf("%d requests were sent to one machine, want 1", len(reqs))
		}
		var sent proto.AISearch
		if err := reqs[0].Decode(&sent); err != nil || sent != q {
			t.Errorf("the request sent is %+v (%v), want %+v", sent, err, q)
		}
	}
	d.allClosed(t)
}

func TestTheHelloOfASearchIsARemoteOneShotThatClaimsAiIndex(t *testing.T) {
	h := Hello("1.2.3")
	if h.Kind != proto.KindOneshot || !h.Remote || h.Gen != proto.Gen || h.Version != "1.2.3" ||
		!slices.Equal(h.Caps, []string{proto.CapAIIndex}) || h.Pane != "" || h.Env != nil {
		t.Errorf("the hello is %+v", h)
	}
}

func TestAPeerWithoutAiIndexIsSkippedWithoutBeingAsked(t *testing.T) {
	d := newDialer(t, map[string]peer{
		"old": {caps: []string{proto.CapStateGet, proto.CapAILaunch}, answer: answering(t, "old", conv(idA, at, "x"))},
	})
	answers := Search(context.Background(), Options{Dialer: d, Machines: []string{"old"}}, proto.AISearch{})
	a := byMachine(t, answers, "old")
	if a.Searched() || a.Reason != NoIndex || a.Skipped == "" || len(a.Result.Items) != 0 {
		t.Errorf("the answer of a machine without ai-index is %+v", a)
	}
	if len(d.links) != 1 || len(d.links[0].requests()) != 0 {
		t.Errorf("the machine without ai-index was sent %d messages", len(d.links[0].requests()))
	}
	d.allClosed(t)
}

func TestAPeerThatNeedsALoginIsSkippedWhenLoginIsOff(t *testing.T) {
	peers := map[string]peer{
		"away": {noLogin: true, caps: []string{proto.CapAIIndex}, answer: answering(t, "away", conv(idA, at, "x"))},
	}
	d := newDialer(t, peers)
	a := byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"away"}}, proto.AISearch{}), "away")
	if a.Reason != NeedsLogin || !strings.Contains(a.Skipped, "away") || len(d.links) != 0 {
		t.Errorf("without login the answer is %+v and %d links were opened", a, len(d.links))
	}
	if got := d.dialed(); len(got) != 1 || got[0].login {
		t.Errorf("the dials are %+v, want one that may not log in", got)
	}

	// A person's search may log in, and is answered.
	d = newDialer(t, peers)
	a = byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"away"}, Login: true}, proto.AISearch{}), "away")
	if !a.Searched() || len(a.Result.Items) != 1 {
		t.Errorf("with login the answer is %+v", a)
	}
	d.allClosed(t)

	// Every other failure of a dial keeps its reason.
	for reason, want := range map[remote.Reason]SkipReason{
		remote.Unreachable: Unreachable, remote.NoDevtools: NoDevtools, remote.NoServer: NoServer,
		remote.Incompatible: Incompatible, remote.Auth: Auth, remote.HostKey: HostKey,
		remote.Protocol: Protocol, "a-reason-of-later": Protocol,
	} {
		d := newDialer(t, map[string]peer{"m": {fail: &remote.Failure{Reason: reason, Text: "the \x1b[31mline\x1b[0m\nof " + string(reason)}}})
		a := byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"m"}, Login: true}, proto.AISearch{}), "m")
		if a.Reason != want || strings.ContainsAny(a.Skipped, "\x1b\n") || !strings.Contains(a.Skipped, string(reason)) {
			t.Errorf("a dial that failed as %s gives %s %q, want %s and its line without control characters", reason, a.Reason, a.Skipped, want)
		}
	}
}

func TestASlowPeerIsCutAtTheWaitWhileTheOthersAnswer(t *testing.T) {
	d := newDialer(t, map[string]peer{
		"fast":       {caps: []string{proto.CapAIIndex}, answer: answering(t, "fast", conv(idA, at, "x"))},
		"silent":     {caps: []string{proto.CapAIIndex}},
		"slow-dial":  {dialDelay: time.Hour, caps: []string{proto.CapAIIndex}},
		"stuck-dial": {dialDelay: 600 * time.Millisecond, ignoreCtx: true, caps: []string{proto.CapAIIndex}},
	})
	// The stuck dial does not stop when its context ends: it is waited
	// for no longer than the close wait.
	const wait, closeWait = 200 * time.Millisecond, 100 * time.Millisecond
	start := time.Now()
	answers := Search(context.Background(), Options{Dialer: d, Machines: []string{"fast", "silent", "slow-dial", "stuck-dial"}, Wait: wait, CloseWait: closeWait}, proto.AISearch{})
	took := time.Since(start)
	if took < wait+closeWait || took > wait+closeWait+300*time.Millisecond {
		t.Errorf("the search took %v, want about its wait of %v and its close wait of %v", took, wait, closeWait)
	}
	if a := byMachine(t, answers, "fast"); !a.Searched() || len(a.Result.Items) != 1 {
		t.Errorf("the fast machine's answer is %+v", a)
	}
	for _, m := range []string{"silent", "slow-dial", "stuck-dial"} {
		if a := byMachine(t, answers, m); a.Reason != Timeout || !strings.Contains(a.Skipped, wait.String()) {
			t.Errorf("%s gives %s %q, want a timeout after %v", m, a.Reason, a.Skipped, wait)
		}
	}
	// The link the stuck dial returns after its cut is closed then.
	if n := d.waitLinks(3); n != 3 {
		t.Errorf("%d links were opened, want those of fast, silent and stuck-dial", n)
	}
	d.allClosed(t)

	// A Wait of 0 is the default.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	a := byMachine(t, Search(ctx, Options{Dialer: d, Machines: []string{"silent"}}, proto.AISearch{}), "silent")
	if a.Reason != Cancelled || time.Since(start) > time.Second {
		t.Errorf("a search whose context ends gives %s %q after %v, want cancelled at once", a.Reason, a.Skipped, time.Since(start))
	}
	d.allClosed(t)
	if DefaultWait != 20*time.Second {
		t.Errorf("the default wait is %v, want 20 s", DefaultWait)
	}
}

func TestAnErrorReplyOrAResultWithBadRefsIsSkippedOrDropped(t *testing.T) {
	d := newDialer(t, map[string]peer{
		"busy": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			return []proto.Msg{proto.ErrReply(req.ID, proto.CodeLimit, "two searches run \x1b[2Jalready\n"+strings.Repeat("x", 1000))}
		}},
		"odd": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			// a notification first, which is not the answer, then a reply
			// of another kind with the request's id
			return []proto.Msg{proto.Encode(proto.Bell{}), proto.Request(req.ID, proto.Ping{})}
		}},
		"ended": {caps: []string{proto.CapAIIndex}, end: &remote.Failure{Reason: remote.Unreachable, Text: "the connection to ended ended"}},
		"bad": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			good := conv(idA, at, "Kept")
			badRef := conv("gemini:x", at, "No such source")
			// the sessions Claude Code and Codex keep themselves are no
			// conversations of devtools ai any more
			foreign := conv("claude:00000000-0000-4000-8000-000000000007", at, "A session of claude")
			badTime := conv(idB, at, "Bad time")
			badTime.Updated = "yesterday"
			escaped := conv(idC, at, "A \x1b]0;title\x07 title")
			return []proto.Msg{proto.OKReply(req.ID, proto.AISearchResult{Conversations: []proto.AIConversation{badRef, foreign, good, badTime, escaped}})}
		}},
	})
	answers := Search(context.Background(), Options{Dialer: d, Machines: []string{"busy", "odd", "ended", "bad"}}, proto.AISearch{})

	a := byMachine(t, answers, "busy")
	if a.Reason != Refused || !strings.HasPrefix(a.Skipped, "limit: two searches run") ||
		strings.ContainsAny(a.Skipped, "\x1b\n") || len(a.Skipped) > MaxDetail {
		t.Errorf("an error reply gives %s %q, want refused with its code and text on one bounded line", a.Reason, a.Skipped)
	}
	if a := byMachine(t, answers, "odd"); a.Reason != Protocol || !strings.Contains(a.Skipped, proto.TypePing) {
		t.Errorf("a reply of another kind gives %s %q, want protocol", a.Reason, a.Skipped)
	}
	if a := byMachine(t, answers, "ended"); a.Reason != Unreachable || !strings.Contains(a.Skipped, "ended") {
		t.Errorf("a link that ended gives %s %q, want unreachable with its line", a.Reason, a.Skipped)
	}
	a = byMachine(t, answers, "bad")
	if got, want := refs(a.Result.Items), []string{"bad " + idA, "bad " + idC}; !a.Searched() || !slices.Equal(got, want) {
		t.Fatalf("the answer with bad refs is %+v, want only %v", a, want)
	}
	if title := a.Result.Items[1].Title; strings.ContainsAny(title, "\x1b\x07") {
		t.Errorf("a title keeps its control characters: %q", title)
	}
	d.allClosed(t)
}

func TestEveryLinkIsClosedWhateverHappened(t *testing.T) {
	d := newDialer(t, map[string]peer{
		"answers": {caps: []string{proto.CapAIIndex}, answer: answering(t, "answers", conv(idA, at, "x"))},
		"refuses": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			return []proto.Msg{proto.ErrReply(req.ID, proto.CodeInternal, "no")}
		}},
		"garbled": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			return []proto.Msg{proto.OKReply(req.ID, map[string]any{"conversations": "not a list"})}
		}},
		"old":    {caps: nil},
		"silent": {caps: []string{proto.CapAIIndex}},
		"ends":   {caps: []string{proto.CapAIIndex}, end: &remote.Failure{Reason: remote.Protocol, Text: "a message over 4 MiB"}},
		"late":   {dialDelay: 300 * time.Millisecond, ignoreCtx: true, caps: []string{proto.CapAIIndex}},
		"fails":  {fail: &remote.Failure{Reason: remote.NoServer}},
	})
	machines := []string{"answers", "refuses", "garbled", "old", "silent", "ends", "late", "fails"}
	answers := Search(context.Background(), Options{Dialer: d, Machines: machines, Wait: 100 * time.Millisecond}, proto.AISearch{})
	want := map[string]SkipReason{
		"answers": "", "refuses": Refused, "garbled": Protocol, "old": NoIndex,
		"silent": Timeout, "ends": Protocol, "late": Timeout, "fails": NoServer,
	}
	for m, reason := range want {
		if a := byMachine(t, answers, m); a.Reason != reason {
			t.Errorf("%s gives %s %q, want %q", m, a.Reason, a.Skipped, reason)
		}
	}
	if n := d.waitLinks(len(machines) - 1); n != len(machines)-1 {
		t.Errorf("%d links were opened, want %d", n, len(machines)-1)
	}
	d.allClosed(t)
}

func TestOnlyAnOkWithAListOfConversationsAnswersASearch(t *testing.T) {
	ok := func(body any) func(proto.Msg) []proto.Msg {
		return func(req proto.Msg) []proto.Msg { return []proto.Msg{proto.OKReply(req.ID, body)} }
	}
	d := newDialer(t, map[string]peer{
		// a named reply that answers another request, with the id of the
		// search: a server that replies to the wrong thing
		"snapshot": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			return []proto.Msg{proto.Request(req.ID, proto.Snapshot{})}
		}},
		"bare":  {caps: []string{proto.CapAIIndex}, answer: ok(nil)},
		"null":  {caps: []string{proto.CapAIIndex}, answer: ok(map[string]any{"machine": "null", "conversations": nil})},
		"empty": {caps: []string{proto.CapAIIndex}, answer: ok(proto.AISearchResult{Machine: "empty", Conversations: []proto.AIConversation{}})},
	})
	answers := Search(context.Background(), Options{Dialer: d, Machines: []string{"snapshot", "bare", "null", "empty"}}, proto.AISearch{})
	if a := byMachine(t, answers, "snapshot"); a.Reason != Protocol || !strings.Contains(a.Skipped, proto.TypeStateSnapshot) {
		t.Errorf("a state.snapshot that answers the search gives %s %q, want protocol naming it", a.Reason, a.Skipped)
	}
	for _, m := range []string{"bare", "null"} {
		if a := byMachine(t, answers, m); a.Reason != Protocol || !strings.Contains(a.Skipped, "conversations") {
			t.Errorf("an ok without a list of conversations (%s) gives %s %q, want protocol", m, a.Reason, a.Skipped)
		}
	}
	// A search that matched nothing is an answer all the same.
	if a := byMachine(t, answers, "empty"); !a.Searched() || len(a.Result.Items) != 0 || a.Result.Items == nil {
		t.Errorf("an ok with an empty list of conversations gives %+v, want searched with none", a)
	}
	d.allClosed(t)
}

func TestAPagePeerCutShortIsContinuedUpToTheLimit(t *testing.T) {
	// The machine's encoding of its first page passed the bound of the
	// wire, which left out all but two of its conversations and gave a
	// next; the rest follow from that next.
	all := []proto.AIConversation{
		conv(idA, at.Add(5*time.Minute), "one"), conv(idB, at.Add(4*time.Minute), "two"),
		conv(idC, at.Add(3*time.Minute), "three"),
		conv("devtools:11111111-2222-4333-8444-555555555504", at.Add(2*time.Minute), "four"),
		conv("devtools:11111111-2222-4333-8444-555555555505", at.Add(time.Minute), "five"),
		conv("devtools:11111111-2222-4333-8444-555555555506", at, "six"),
	}
	cuts := map[string]struct {
		from, to int
		next     string
	}{
		"":            {0, 2, "after-two"},
		"after-two":   {2, 3, "after-three"},
		"after-three": {3, 6, "after-six"},
	}
	var asked []proto.AISearch
	d := newDialer(t, map[string]peer{
		"cut": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			var q proto.AISearch
			if err := req.Decode(&q); err != nil {
				t.Fatal(err)
			}
			asked = append(asked, q)
			c, ok := cuts[q.Cursor]
			if !ok {
				return []proto.Msg{proto.ErrReply(req.ID, proto.CodeInvalid, "no such cursor")}
			}
			to := min(c.to, c.from+q.PageLimit())
			return []proto.Msg{proto.OKReply(req.ID, proto.AISearchResult{Conversations: all[c.from:to], Next: c.next})}
		}},
	})
	a := byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"cut"}}, proto.AISearch{Text: "x", Limit: 5}), "cut")
	if got, want := refs(a.Result.Items), []string{"cut " + idA, "cut " + idB, "cut " + idC, "cut " + all[3].Ref, "cut " + all[4].Ref}; !a.Searched() || !slices.Equal(got, want) {
		t.Fatalf("the answer of a machine that cut its page is %v (%s %q), want %v", got, a.Reason, a.Skipped, want)
	}
	if a.Result.Next == "" {
		t.Errorf("the machine has a sixth conversation, but its answer has no next")
	}
	want := []proto.AISearch{{Text: "x", Limit: 5}, {Text: "x", Limit: 3, Cursor: "after-two"}, {Text: "x", Limit: 2, Cursor: "after-three"}}
	if !slices.Equal(asked, want) {
		t.Errorf("the machine was asked %+v, want %+v", asked, want)
	}

	// A continuation that fails keeps what came before it, and its next,
	// so that a merge goes no further than its last.
	delete(cuts, "after-three")
	asked = nil
	a = byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"cut"}}, proto.AISearch{Text: "x", Limit: 5}), "cut")
	if got := refs(a.Result.Items); !a.Searched() || len(got) != 3 || a.Result.Next == "" {
		t.Errorf("a continuation that failed gives %v, next %q (%s %q), want the first three and a next", got, a.Result.Next, a.Reason, a.Skipped)
	}
	d.allClosed(t)
}

func TestAPageOfAnOlderPeerHoldingOnlyHarnessSessionsIsContinued(t *testing.T) {
	// An older devtools still answers with the sessions of Claude Code and
	// Codex, which are dropped: a page that held only those, first or
	// between two others, goes on from its next to the conversations
	// after it, and a next that does not move ends the machine.
	older := []proto.AIConversation{
		conv("claude:11111111-2222-4333-8444-555555555507", at.Add(5*time.Minute), "claude"),
		conv(idA, at.Add(4*time.Minute), "one"),
		conv("codex:11111111-2222-4333-8444-555555555508", at.Add(3*time.Minute), "codex"),
		conv(idB, at.Add(2*time.Minute), "two"),
	}
	pages := map[string]struct {
		from, to int
		next     string
	}{
		"":       {0, 1, "after1"},
		"after1": {1, 2, "after2"},
		"after2": {2, 3, "after3"},
		"after3": {3, 4, "after4"},
		"after4": {4, 4, "after4"},
	}
	var asked []string
	d := newDialer(t, map[string]peer{
		"older": {caps: []string{proto.CapAIIndex}, answer: func(req proto.Msg) []proto.Msg {
			var q proto.AISearch
			if err := req.Decode(&q); err != nil {
				t.Fatal(err)
			}
			asked = append(asked, q.Cursor)
			p, ok := pages[q.Cursor]
			if !ok {
				return []proto.Msg{proto.ErrReply(req.ID, proto.CodeInvalid, "no such cursor")}
			}
			return []proto.Msg{proto.OKReply(req.ID, proto.AISearchResult{Conversations: older[p.from:p.to], Next: p.next})}
		}},
	})
	a := byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"older"}}, proto.AISearch{Text: "x", Limit: 1}), "older")
	if got, want := refs(a.Result.Items), []string{"older " + idA}; !a.Searched() || !slices.Equal(got, want) || a.Result.Next != "after2" {
		t.Fatalf("a first page of a Claude session alone gives %v, next %q (%s %q), want %v and the next after it", got, a.Result.Next, a.Reason, a.Skipped, want)
	}
	asked = nil
	a = byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"older"}}, proto.AISearch{Text: "x", Limit: 1, Cursor: "after2"}), "older")
	if got, want := refs(a.Result.Items), []string{"older " + idB}; !a.Searched() || !slices.Equal(got, want) {
		t.Fatalf("a page of a Codex thread between two conversations gives %v (%s %q), want %v", got, a.Reason, a.Skipped, want)
	}
	if want := []string{"after2", "after3"}; !slices.Equal(asked, want) {
		t.Errorf("the machine was asked from %q, want %q", asked, want)
	}
	asked = nil
	a = byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"older"}}, proto.AISearch{Text: "x", Limit: 2, Cursor: "after3"}), "older")
	if got := refs(a.Result.Items); !a.Searched() || len(got) != 1 || len(asked) != 2 {
		t.Errorf("a machine whose next does not move gives %v after %q, want its one conversation after two asks", got, asked)
	}
	d.allClosed(t)
}

func TestACutDialIsWaitedForUntilItHasStopped(t *testing.T) {
	// The real dial kills its ssh when its context ends and returns once
	// it is reaped; Search waits for that, so that a command that exits
	// once Search returned leaves no ssh behind.
	stopped := make(chan time.Time, 1)
	d := newDialer(t, map[string]peer{
		"stopping": {dialDelay: time.Hour, stopDelay: 150 * time.Millisecond, stopped: stopped, caps: []string{proto.CapAIIndex}},
	})
	const wait = 100 * time.Millisecond
	a := byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"stopping"}, Wait: wait}, proto.AISearch{}), "stopping")
	returned := time.Now()
	if a.Reason != Timeout {
		t.Errorf("the dial cut gives %s %q, want a timeout", a.Reason, a.Skipped)
	}
	select {
	case at := <-stopped:
		if at.After(returned) {
			t.Errorf("Search returned %v before the dial it cut had stopped", at.Sub(returned))
		}
	default:
		t.Errorf("Search returned before the dial it cut had stopped")
	}

	// A dial that does not stop is waited for no longer than CloseWait.
	d = newDialer(t, map[string]peer{
		"stuck": {dialDelay: time.Hour, stopDelay: time.Hour, caps: []string{proto.CapAIIndex}},
	})
	start := time.Now()
	a = byMachine(t, Search(context.Background(), Options{Dialer: d, Machines: []string{"stuck"}, Wait: wait, CloseWait: wait}, proto.AISearch{}), "stuck")
	if took := time.Since(start); a.Reason != Timeout || took < 2*wait || took > 2*wait+300*time.Millisecond {
		t.Errorf("a dial that does not stop gives %s after %v, want a timeout after its wait and close wait of %v each", a.Reason, took, wait)
	}
	if DefaultCloseWait != 5*time.Second {
		t.Errorf("the default close wait is %v, want 5 s", DefaultCloseWait)
	}
}
