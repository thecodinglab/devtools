package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
)

func TestProbeReadsModelsEffortsAndTheLogin(t *testing.T) {
	tr, err := aitest.Load("testdata/probe.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	r := aitest.NewReplay(t, tr)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := testDriver().Probe(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "0.174.0" || !info.LoggedIn || info.Provisional {
		t.Fatalf("Probe = %+v", info)
	}
	if len(info.Models) != 11 {
		t.Fatalf("the probe found %d models, want the 11 of model/list: %+v", len(info.Models), info.Models)
	}
	i := slices.IndexFunc(info.Models, func(m harness.Model) bool { return m.ID == "gpt-6.2-sol" })
	if i < 0 || !slices.Equal(info.Models[i].Efforts, []string{"low", "medium", "high", "xhigh", "max", "ultra"}) {
		t.Fatalf("the models of the probe: %+v", info.Models)
	}
	if argv := r.Last().Argv(); !slices.Equal(argv, []string{"codex", "app-server"}) {
		t.Fatalf("the probe ran %q", argv)
	}
}

// probeTranscript is an app-server that reports a version and an account:
// account is the JSON of account/read's account, requires whether the
// provider needs an OpenAI login.
func probeTranscript(t *testing.T, version, account string, requires bool) *aitest.Transcript {
	t.Helper()
	text := strings.Join([]string{
		`> {"id":1,"method":"initialize","params":{"clientInfo":{"name":"devtools","version":"dev"},"capabilities":{"experimentalApi":true}}}`,
		fmt.Sprintf(`< {"id":1,"result":{"userAgent":"devtools/%s (Mac OS 27.2.1; arm64)"}}`, version),
		`> {"method":"initialized"}`,
		`> {"id":2,"method":"model/list","params":{}}`,
		`< {"method":"account/updated","params":{"authMode":"chatgpt"}}`,
		`< {"id":2,"result":{"data":[{"id":"a","hidden":false,"supportedReasoningEfforts":[{"reasoningEffort":"low","description":""}]},{"id":"secret","hidden":true,"supportedReasoningEfforts":[]}],"nextCursor":"page2"}}`,
		`> {"id":3,"method":"model/list","params":{"cursor":"page2"}}`,
		`< {"id":3,"result":{"data":[{"id":"b","hidden":false,"supportedReasoningEfforts":[]}],"nextCursor":null}}`,
		`> {"id":4,"method":"account/read","params":{}}`,
		fmt.Sprintf(`< {"id":4,"result":{"account":%s,"requiresOpenaiAuth":%v}}`, account, requires),
		`# {"eof":true}`,
		`# {"exit":0}`,
	}, "\n")
	tr, err := aitest.Parse(version+".ndjson", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestProbeFollowsModelPagesAndTellsTheLogin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := testDriver()
	info, err := d.Probe(ctx, aitest.NewReplay(t, probeTranscript(t, TestedVersion, "null", true)))
	if err != nil {
		t.Fatal(err)
	}
	if info.LoggedIn {
		t.Fatalf("no account and an OpenAI login required, yet logged in: %+v", info)
	}
	if len(info.Models) != 2 || info.Models[0].ID != "a" || info.Models[1].ID != "b" || !slices.Equal(info.Models[0].Efforts, []string{"low"}) {
		t.Fatalf("the models of two pages without the hidden one: %+v", info.Models)
	}
	// A provider that needs no OpenAI login counts as logged in.
	if info, err := d.Probe(ctx, aitest.NewReplay(t, probeTranscript(t, TestedVersion, "null", false))); err != nil || !info.LoggedIn {
		t.Fatalf("Probe without a required login = %+v, %v", info, err)
	}
}

func TestProbeRefusesAVersionBelowTheMinimumAndMarksANewerOneProvisional(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := testDriver()

	old := strings.Join([]string{
		`> {"id":1,"method":"initialize","params":{"clientInfo":{"name":"devtools","version":"dev"},"capabilities":{"experimentalApi":true}}}`,
		`< {"id":1,"result":{"userAgent":"devtools/0.173.9 (Mac OS 27.2.1; arm64)"}}`,
		`# {"eof":true}`,
	}, "\n")
	tr, err := aitest.Parse("old.ndjson", strings.NewReader(old))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Probe(ctx, aitest.NewReplay(t, tr))
	var verr *harness.VersionError
	if !errors.As(err, &verr) || verr.Got.String() != "0.173.9" || verr.Min.String() != MinVersion {
		t.Fatalf("Probe of 0.173.9 = %v, want a VersionError", err)
	}
	if _, err := d.Start(ctx, aitest.NewReplay(t, tr), harness.Options{}); !errors.As(err, &verr) {
		t.Fatalf("Start of 0.173.9 = %v, want a VersionError", err)
	}

	info, err := d.Probe(ctx, aitest.NewReplay(t, probeTranscript(t, "0.175.0", `{"type":"apiKey"}`, true)))
	if err != nil || !info.Provisional || info.Version != "0.175.0" || !info.LoggedIn {
		t.Fatalf("Probe of 0.175.0 = %+v, %v; want it provisional and logged in", info, err)
	}
}

// thread/start passes the sandbox read-only, never danger-full-access or
// workspace-write: with either, Codex 0.174.0 writes the directory into
// the user's ~/.codex/config.toml as a trusted project (sandboxReadOnly).
// Every turn/start turns the sandbox off.
func TestThreadStartPassesNeverAndReadOnlyAndEveryTurnStartDangerFullAccess(t *testing.T) {
	s, thread := startWire(t, testDriver(), harness.Options{Cwd: "/w", Model: "gpt-6-luna", Effort: "low"})
	if thread.Params["approvalPolicy"] != "never" || thread.Params["sandbox"] != "read-only" {
		t.Fatalf("thread/start = %s, want never and read-only, so that Codex records no project trust", thread.raw)
	}
	if thread.Params["cwd"] != "/w" || thread.Params["model"] != "gpt-6-luna" {
		t.Fatalf("thread/start without the cwd and model: %s", thread.raw)
	}
	if _, ok := thread.Params["effort"]; ok {
		t.Fatalf("thread/start of 0.174.0 takes no effort: %s", thread.raw)
	}
	checkTurnStart := func(m message, model, effort string) {
		t.Helper()
		if m.Params["approvalPolicy"] != "never" || sub(m.Params, "sandboxPolicy", "type") != "dangerFullAccess" {
			t.Fatalf("turn/start without never and dangerFullAccess: %s", m.raw)
		}
		if m.Params["threadId"] != threadID || m.Params["model"] != model || m.Params["effort"] != effort {
			t.Fatalf("turn/start = %s, want the thread, model %s and effort %s", m.raw, model, effort)
		}
	}
	checkTurnStart(s.start("one", turnOne), "gpt-6-luna", "low")

	// A held message starts with the same policy, and with the model and
	// effort set since.
	if err := s.SetModel(context.Background(), "gpt-6-sol", "high"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), harness.Input{Text: "two"}); err != nil {
		t.Fatal(err)
	}
	s.w.quiet(30*time.Millisecond, "a message queued during a turn")
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	checkTurnStart(s.w.expect(methodTurnStart), "gpt-6-sol", "high")

	// A resume passes them as well.
	_, resume := startWire(t, testDriver(), harness.Options{Resume: "thread-0"})
	if resume.Params["threadId"] != "thread-0" || resume.Params["approvalPolicy"] != "never" ||
		resume.Params["sandbox"] != "danger-full-access" || resume.Params["excludeTurns"] != true {
		t.Fatalf("thread/resume = %s", resume.raw)
	}
}

func TestStartReportsTheThreadAsTheSession(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w", Effort: "low"})
	info := s.Info()
	if info.Harness != harness.Codex || info.ID != threadID || info.Version != TestedVersion || info.Model != "gpt-6-luna" ||
		info.Effort != "low" || info.Cwd != "/w" || info.Pid != 4242 {
		t.Fatalf("Info = %+v", info)
	}
	// SetModel writes nothing and reports the change.
	if err := s.SetModel(context.Background(), "gpt-6-sol", ""); err != nil {
		t.Fatal(err)
	}
	if ev := s.event(); ev.Session == nil || ev.Session.Model != "gpt-6-sol" || ev.Session.Effort != "low" {
		t.Fatalf("after SetModel: %+v", ev)
	}
	s.w.quiet(30*time.Millisecond, "SetModel")
}

func TestACodexForkSendsThreadForkWithoutTurnsAndTheMCPKeys(t *testing.T) {
	o := everyOption
	o.Resume, o.Fork = "thread-0", true
	o.Instructions = "Use the devtools tools."
	s, fork := startWire(t, testDriver(), o)
	p := fork.Params
	if p["threadId"] != "thread-0" || p["excludeTurns"] != true || p["approvalPolicy"] != "never" ||
		p["sandbox"] != "danger-full-access" || p["cwd"] != "/w" || p["model"] != "gpt-6-luna" {
		t.Fatalf("thread/fork = %s", fork.raw)
	}
	if _, ok := p["developerInstructions"]; ok {
		t.Fatalf("a fork sent instructions its copied history holds already: %s", fork.raw)
	}
	// The MCP keys go again, exactly those a resume sends.
	_, resume := startWire(t, testDriver(), withResume(everyOption))
	if got, want := fmt.Sprint(p["config"]), fmt.Sprint(resume.Params["config"]); got != want || !strings.Contains(got, "mcp_servers.devtools.command") {
		t.Fatalf("the fork's config %s, the resume's %s", got, want)
	}
	// The session is the fork's thread, from the answer, not the thread
	// it was forked from.
	if id := s.Info().ID; id != threadID {
		t.Fatalf("the forked session reports the thread %q, want %q", id, threadID)
	}
	if m := s.start("go on", turnOne); m.Params["threadId"] != threadID {
		t.Fatalf("the fork's first turn/start = %s", m.raw)
	}

	// The scenario, recorded with 0.174.0: as after thread/start, neither
	// thread/started nor a thread/status/changed comes before the first
	// turn/start, so the driver needs neither to begin the fork.
	tr, err := aitest.Load("testdata/fork.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tr.Lines {
		if l.Kind == aitest.Client && strings.Contains(l.Text, `"method":"`+methodTurnStart+`"`) {
			break
		}
		if l.Kind == aitest.Harness && (strings.Contains(l.Text, `"method":"thread/started"`) || strings.Contains(l.Text, `"method":"thread/status/changed"`)) {
			t.Fatalf("line %d of the fork comes before its first turn/start: %s", l.N, l.Text)
		}
	}
	// The first Session event is the fork's thread, and its first turn
	// runs there.
	evs := playScenario(t, "testdata/fork.ndjson")
	aitest.AssertEvents(t, "testdata/fork.events.golden", evs)
	if len(evs) == 0 || evs[0].Session == nil || evs[0].Session.ID != "00000000-0000-4000-8000-000000000003" {
		t.Fatalf("the fork's first event: %+v", evs)
	}
	// Codex reports no total after the thread/fork answer, so the first
	// turn's base is its first update's total less that request: the
	// turn's usage, not the parent's 15588 input and 5 output as well.
	var usage *harness.Usage
	for _, ev := range evs {
		if ev.Usage != nil {
			usage = ev.Usage
		}
	}
	if usage == nil || usage.In != 16126 || usage.CachedIn != 14592 || usage.Out != 6 || usage.ContextUsed != 16132 {
		t.Fatalf("the fork's first turn used %+v, want in 16126, cached 14592, out 6", usage)
	}

	if _, err := testDriver().Start(context.Background(), aitest.NewReplay(t), harness.Options{Fork: true}); !errors.Is(err, harness.ErrForkWithoutResume) {
		t.Fatalf("a fork of nothing: %v", err)
	}
}

// startCut starts a fork of thread-0 cut before the turn turn-1 on a
// wire, answers initialize and thread/fork, and returns the thread/revert
// the driver sent and the channel Start's return arrives on. A
// thread/status/changed comes between the two answers.
func startCut(t *testing.T) (w *wire, revert message, started <-chan startResult) {
	t.Helper()
	w = newWire(t)
	ch := make(chan startResult, 1)
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) { return w, nil })
	o := harness.Options{Cwd: "/w", Resume: "thread-0", Fork: true, Cut: &harness.Cut{Item: "item-1", Turn: "turn-1"}}
	go func() {
		s, err := testDriver().Start(context.Background(), sp, o)
		ch <- startResult{s, err}
	}()
	w.answer(w.expect(methodInitialize), `{"userAgent":"devtools/`+TestedVersion+` (Mac OS 27.2.1; arm64)"}`)
	w.next() // initialized
	fork := w.expect(methodThreadFork)
	if fork.Params["threadId"] != "thread-0" || fork.Params["excludeTurns"] != true {
		t.Fatalf("a cut fork's thread/fork = %s, not a plain fork's", fork.raw)
	}
	w.answer(fork, `{"thread":{"id":"`+threadID+`"},"model":"gpt-6-luna","reasoningEffort":null,"cwd":"/w"}`)
	w.frame(`{"method":"thread/status/changed","params":{"threadId":"` + threadID + `","status":{"type":"idle"}}}`)
	revert = w.expect(methodThreadRevert)
	return w, revert, ch
}

type startResult struct {
	s   harness.Session
	err error
}

// TestACodexForkCutBeforeATurnRevertsTheNewThreadBeforeIt: after the
// thread/fork answer the driver reverts the new thread, never the one it
// forked from, before the cut's turn, and the session begins, with the
// fork's id, once the revert has answered. testdata/fork-cut.ndjson plays
// the same to its golden.
func TestACodexForkCutBeforeATurnRevertsTheNewThreadBeforeIt(t *testing.T) {
	w, revert, started := startCut(t)
	if len(revert.Params) != 2 || revert.Params["threadId"] != threadID || revert.Params["beforeTurnId"] != "turn-1" {
		t.Fatalf("thread/revert = %s, want the fork's thread %s before turn-1", revert.raw, threadID)
	}
	w.quiet(30*time.Millisecond, "the revert is not answered yet")
	w.answer(revert, `{"thread":{"id":"`+threadID+`","turns":[]}}`)
	st := <-started
	if st.err != nil {
		t.Fatal(st.err)
	}
	s := &session{Session: st.s.(*Session), w: w, t: t}
	if ev := s.event(); ev.Session == nil || ev.Session.ID != threadID {
		t.Fatalf("the cut fork's first event is %+v, not its session", ev)
	}
	// The status that came before the revert's answer follows the
	// Session event, as a resume's does.
	if ev := s.event(); ev.Status == nil || ev.Status.State != harness.StatusIdle {
		t.Fatalf("after the session: %+v", ev)
	}
	if m := s.start("go on", turnOne); m.Params["threadId"] != threadID {
		t.Fatalf("the cut fork's first turn/start = %s", m.raw)
	}

	evs := playScenario(t, "testdata/fork-cut.ndjson")
	if len(evs) == 0 || evs[0].Session == nil || evs[0].Session.ID != "00000000-0000-4000-8000-000000000003" {
		t.Fatalf("the scenario's first event: %+v", evs)
	}
}

// TestACodexForkThatCannotBeCutFailsWithErrNoCut: a revert Codex refuses
// ends the app-server as a failed start does and fails with
// harness.ErrNoCut and Codex's error; a cut without a turn and a cut
// without a fork start no app-server.
func TestACodexForkThatCannotBeCutFailsWithErrNoCut(t *testing.T) {
	w, revert, started := startCut(t)
	w.frame(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"turn not found: turn-1"}}`, revert.ID))
	st := <-started
	var rerr *RPCError
	if st.s != nil || !errors.Is(st.err, harness.ErrNoCut) || !errors.As(st.err, &rerr) || rerr.Method != methodThreadRevert {
		t.Fatalf("Start of a fork Codex would not revert: %v, %v", st.s, st.err)
	}
	if !w.isClosed() {
		t.Fatal("the failed cut left the app-server's pipes open")
	}

	spawned := 0
	sp := spawnFunc(func(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
		spawned++
		return newWire(t), nil
	})
	o := harness.Options{Resume: "thread-0", Fork: true, Cut: &harness.Cut{Item: "item-1"}}
	if _, err := testDriver().Start(context.Background(), sp, o); !errors.Is(err, harness.ErrNoCut) {
		t.Fatalf("a cut without a turn: %v", err)
	}
	o.Cut.Turn, o.Fork = "turn-1", false
	if _, err := testDriver().Start(context.Background(), sp, o); !errors.Is(err, harness.ErrCutWithoutFork) {
		t.Fatalf("a cut without a fork: %v", err)
	}
	if spawned != 0 {
		t.Fatalf("%d app-servers started for cuts refused before", spawned)
	}
}

func TestACodexReviewStartsWithReviewStartAndItsExitedReviewIsTheFinalMessage(t *testing.T) {
	evs, calls := playScenarioCalls(t, "testdata/review.ndjson")
	aitest.AssertEvents(t, "testdata/review.events.golden", evs)
	if len(calls.reviews) != 1 {
		t.Fatalf("the reviews returned %q", calls.reviews)
	}
	ref := calls.reviews[0]
	var refs []harness.TurnRef
	var final *harness.Item
	for _, ev := range evs {
		if ev.Turn != nil {
			refs = append(refs, ev.Turn.Ref)
		}
		// The final message is the last final agent item that has ended,
		// in any state, as the host takes it. Codex starts an empty
		// final_answer agentMessage before the findings and never
		// completes it: left running to the turn's end, it ended
		// interrupted after the findings and took their place.
		it := ev.Item
		if it == nil {
			continue
		}
		if it.State == harness.ItemInterrupted {
			t.Errorf("the review that ended well has an interrupted item: %+v", it)
		}
		if it.Type == harness.ItemAgent && it.Phase == harness.PhaseFinal && it.State != harness.ItemRunning {
			final = it
		}
	}
	if !slices.Equal(refs, []harness.TurnRef{ref, ref}) {
		t.Fatalf("Review returned %q, the turn events carry %q", ref, refs)
	}
	if final == nil || !strings.HasPrefix(final.Text, "A negative input leaves the global mutex locked") {
		t.Fatalf("the final agent message of the review: %+v", final)
	}
}

// review starts a review of the uncommitted changes and returns the
// review/start line, and a channel that gets what Review returned.
func (s *session) review() (message, chan reviewed) {
	s.t.Helper()
	ch := make(chan reviewed, 1)
	go func() {
		ref, err := s.Review(context.Background(), harness.ReviewTarget{Kind: harness.ReviewUncommitted})
		ch <- reviewed{ref, err}
	}()
	return s.w.expect(methodReviewStart), ch
}

type reviewed struct {
	ref harness.TurnRef
	err error
}

// reviewAnswer is review/start's answer as 0.174.0 gives it: the review's
// turn with no rootTurnId.
func reviewAnswer(turn string) string {
	return `{"turn":{"id":"` + turn + `","rootTurnId":null,"items":[],"status":"inProgress","error":null,"durationMs":null},"reviewThreadId":"` + threadID + `"}`
}

// reviewExecStarted is the turn/started of a review's execution as 0.174.0
// sends it: another id, with the review's turn as its root.
func reviewExecStarted(exec, review string) string {
	return fmt.Sprintf(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"rootTurnId":%q,"items":[],"status":"inProgress","error":null}}}`, threadID, exec, review)
}

func TestAReviewIsOneTurnUnderItsOwnIDThoughItsExecutionHasAnother(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	// A call the driver should not wait on fails the test instead of
	// hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, ch := s.review()
	s.w.answer(m, reviewAnswer("review-1"))
	if r := <-ch; r.err != nil || r.ref != "review-1" {
		t.Fatalf("Review = %q, %v; want review-1", r.ref, r.err)
	}
	// Codex cannot steer a review's turn: a message sent with Steer is held
	// as one sent with Queue, and both start once the review has ended.
	queued, err := s.Send(ctx, harness.Input{Text: "then fix it", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	steered, err := s.Send(ctx, harness.Input{Text: "be brief", Delivery: harness.Steer})
	if err != nil || steered == "review-1" {
		t.Fatalf("a steer during a review = %q, %v; want a held message", steered, err)
	}
	s.w.frame(
		itemNotification(noteItemStarted, "review-1", `{"type":"enteredReviewMode","id":"e1","review":"current changes"}`),
		reviewExecStarted("exec-1", "review-1"),
		itemNotification(noteItemCompleted, "review-1", `{"type":"exitedReviewMode","id":"x1","review":"- [P1] Unlock mu — lock.go:9"}`),
		`{"method":"turn/diff/updated","params":{"threadId":"`+threadID+`","turnId":"exec-1","diff":"d"}}`,
		turnCompletedNote("review-1", "completed"),
	)
	evs := s.until("the review's end", endedTurn)
	var turns []harness.Turn
	var final *harness.Item
	for _, ev := range evs {
		if ev.Turn != nil {
			turns = append(turns, *ev.Turn)
		}
		if it := ev.Item; it != nil && it.Type == harness.ItemAgent && it.Phase == harness.PhaseFinal {
			final = it
		}
	}
	if len(turns) != 2 || turns[0].Phase != harness.TurnStarted || turns[1].Status != harness.TurnOK {
		t.Fatalf("the review's turn events: %+v", turns)
	}
	for _, tu := range turns {
		if tu.ID != "review-1" || tu.Ref != "review-1" {
			t.Fatalf("a turn event of the review names %q with the ref %q", tu.ID, tu.Ref)
		}
	}
	if final == nil || final.Text != "- [P1] Unlock mu — lock.go:9" {
		t.Fatalf("the findings did not reach the review's turn: %s", eventsText(evs))
	}
	if d := s.Diff(); d.Turn != "review-1" || d.Diff != "d" {
		t.Fatalf("the review's diff = %+v", d)
	}

	// The end of the review starts the held messages, one per turn.
	next := s.w.expect(methodTurnStart)
	if lineText(t, next.raw) != "then fix it" {
		t.Fatalf("after the review the driver wrote %s", next.raw)
	}
	s.w.answer(next, `{"turn":{"id":"turn-2","status":"inProgress","error":null,"durationMs":null}}`)
	if ev := s.until("the next turn", func(ev harness.Event) bool { return ev.Turn != nil }); ev[len(ev)-1].Turn.Ref != queued {
		t.Fatalf("the held message's turn: %+v", ev[len(ev)-1].Turn)
	}
	s.w.frame(turnCompletedNote("turn-2", "completed"))
	s.until("the next turn's end", endedTurn)
	if m := s.w.expect(methodTurnStart); lineText(t, m.raw) != "be brief" {
		t.Fatalf("the steered message started as %s", m.raw)
	}
}

func TestAnInterruptOfAReviewNamesItsExecution(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	// A call the driver should not wait on fails the test instead of
	// hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, ch := s.review()
	s.w.answer(m, reviewAnswer("review-1"))
	<-ch
	// Before turn/started the execution is unknown: the interrupt waits
	// for it, and Interrupt does not wait for an answer.
	if err := s.Interrupt(ctx, false); err != nil {
		t.Fatal(err)
	}
	s.w.quiet(30*time.Millisecond, "the review's execution is not known yet")
	s.w.frame(reviewExecStarted("exec-1", "review-1"))
	in := s.w.expect(methodTurnInterrupt)
	if in.Params["turnId"] != "exec-1" {
		t.Fatalf("the interrupt of a review: %s", in.raw)
	}
	// Codex refuses it; another interrupt names the execution at once.
	s.w.frame(`{"id":` + string(in.ID) + `,"error":{"code":-32600,"message":"no"}}`)
	done := make(chan error, 1)
	go func() { done <- s.Interrupt(ctx, false) }()
	in = s.w.expect(methodTurnInterrupt)
	if in.Params["turnId"] != "exec-1" {
		t.Fatalf("the second interrupt of a review: %s", in.raw)
	}
	s.w.answer(in, `{}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.w.frame(turnCompletedNote("review-1", "interrupted"))
	evs := s.until("the review's end", endedTurn)
	if e := evs[len(evs)-1].Turn; e.ID != "review-1" || e.Status != harness.TurnInterrupted {
		t.Fatalf("the review ended as %+v", e)
	}

	// A turn/started that comes before the answer begins the review's turn
	// under its root, once.
	m, ch = s.review()
	s.w.frame(reviewExecStarted("exec-2", "review-2"))
	s.w.answer(m, reviewAnswer("review-2"))
	if r := <-ch; r.err != nil || r.ref != "review-2" {
		t.Fatalf("Review = %q, %v; want review-2", r.ref, r.err)
	}
	go func() { done <- s.Interrupt(ctx, false) }()
	if in := s.w.expect(methodTurnInterrupt); in.Params["turnId"] != "exec-2" {
		t.Fatalf("the interrupt of a review begun by turn/started: %s", in.raw)
	} else {
		s.w.answer(in, `{}`)
	}
	<-done
	s.w.frame(turnCompletedNote("review-2", "interrupted"))
	evs = s.until("the second review's end", endedTurn)
	var turns []harness.Turn
	for _, ev := range evs {
		if ev.Turn != nil {
			turns = append(turns, *ev.Turn)
		}
	}
	if len(turns) != 2 || turns[0].ID != "review-2" || turns[0].Ref != "review-2" || turns[1].ID != "review-2" {
		t.Fatalf("the second review's turn events: %+v", turns)
	}
}

func TestAStartAnsweredWithoutATurnLeavesNoTurnStarting(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	// A call the driver should not wait on fails the test instead of
	// hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, ch := s.review()
	held, err := s.Send(ctx, harness.Input{Text: "held behind the review", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	s.w.answer(m, `null`)
	if r := <-ch; r.err == nil {
		t.Fatalf("a review answered without a turn = %q", r.ref)
	}
	// The held message goes on, and once it has ended a review starts.
	next := s.w.expect(methodTurnStart)
	if lineText(t, next.raw) != "held behind the review" {
		t.Fatalf("after the empty answer the driver wrote %s", next.raw)
	}
	s.w.answer(next, `{"turn":{"id":"turn-1","status":"inProgress","error":null,"durationMs":null}}`)
	if evs := s.until("the held message's turn", func(ev harness.Event) bool { return ev.Turn != nil }); evs[len(evs)-1].Turn.Ref != held {
		t.Fatalf("the held message's turn: %+v", evs[len(evs)-1].Turn)
	}
	s.w.frame(turnCompletedNote("turn-1", "completed"))
	s.until("the turn's end", endedTurn)
	m, ch = s.review()
	s.w.answer(m, `{"reviewThreadId":"`+threadID+`"}`)
	if r := <-ch; r.err == nil {
		t.Fatalf("a review answered without a turn id = %q", r.ref)
	}

	// turn/start alike: the message after it starts at once.
	type sent struct {
		ref harness.TurnRef
		err error
	}
	sc := make(chan sent, 1)
	go func() {
		ref, err := s.Send(ctx, harness.Input{Text: "first"})
		sc <- sent{ref, err}
	}()
	first := s.w.expect(methodTurnStart)
	second, err := s.Send(ctx, harness.Input{Text: "second", Delivery: harness.Queue})
	if err != nil {
		t.Fatal(err)
	}
	s.w.answer(first, `{}`)
	if r := <-sc; r.err == nil {
		t.Fatalf("a turn/start answered without a turn = %q", r.ref)
	}
	m2 := s.w.expect(methodTurnStart)
	if lineText(t, m2.raw) != "second" {
		t.Fatalf("after the empty turn/start answer the driver wrote %s", m2.raw)
	}
	s.w.answer(m2, `{"turn":{"id":"turn-2","status":"inProgress","error":null,"durationMs":null}}`)
	if evs := s.until("the second message's turn", func(ev harness.Event) bool { return ev.Turn != nil }); evs[len(evs)-1].Turn.Ref != second {
		t.Fatalf("the second message's turn: %+v", evs[len(evs)-1].Turn)
	}
}

func TestEachReviewTargetGoesOnTheWireAsTheSchemaSpellsIt(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	ctx := context.Background()
	schema := newChecker(t, "testdata/schema/"+TestedVersion)
	file := "v2/ReviewStartParams.json"
	for i, c := range []struct {
		target harness.ReviewTarget
		want   string
	}{
		{harness.ReviewTarget{Kind: harness.ReviewBase, Branch: "main"}, `{"threadId":"thread-1","target":{"type":"baseBranch","branch":"main"},"delivery":"inline"}`},
		{harness.ReviewTarget{Kind: harness.ReviewUncommitted}, `{"threadId":"thread-1","target":{"type":"uncommittedChanges"},"delivery":"inline"}`},
		{harness.ReviewTarget{Kind: harness.ReviewCustom, Instructions: "Look at the locking."}, `{"threadId":"thread-1","target":{"type":"custom","instructions":"Look at the locking."},"delivery":"inline"}`},
	} {
		turn := fmt.Sprintf("review-%d", i)
		ch := make(chan reviewed, 1)
		go func() {
			ref, err := s.Review(ctx, c.target)
			ch <- reviewed{ref, err}
		}()
		m := s.w.expect(methodReviewStart)
		var line struct {
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(m.raw), &line); err != nil || string(line.Params) != c.want {
			t.Fatalf("review/start of %+v\n got %s\nwant %s", c.target, line.Params, c.want)
		}
		var params any
		json.Unmarshal(line.Params, &params)
		schema.validate(file, "", schema.root(file), params, fmt.Sprintf("the params of %s", c.target.Kind))

		// Codex has started the review's turn; another review, like a
		// message sent now, has to wait for it.
		s.w.answer(m, `{"turn":{"id":"`+turn+`","status":"inProgress","error":null,"durationMs":null},"reviewThreadId":"thread-1"}`)
		if r := <-ch; r.err != nil || string(r.ref) != turn {
			t.Fatalf("Review(%+v) = %q, %v; want the turn %s", c.target, r.ref, r.err, turn)
		}
		if _, err := s.Review(ctx, c.target); err == nil {
			t.Fatal("a review started while one ran")
		}
		s.w.frame(turnCompletedNote(turn, "completed"))
		s.until("the review's end", endedTurn)
	}
	for _, e := range schema.errs {
		t.Error(e)
	}
	if _, err := s.Review(ctx, harness.ReviewTarget{Kind: harness.ReviewBase}); err == nil {
		t.Fatal("a base review without a branch was sent")
	}
	s.w.quiet(30*time.Millisecond, "a refused target")
}

func TestACodexWithoutReviewStartAnswersUnsupported(t *testing.T) {
	s, _ := startWire(t, testDriver(), harness.Options{Cwd: "/w"})
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		_, err := s.Review(ctx, harness.ReviewTarget{Kind: harness.ReviewUncommitted})
		done <- err
	}()
	m := s.w.expect(methodReviewStart)
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32601,"message":"method not found: review/start"}}`)
	err := <-done
	var rerr *RPCError
	if !errors.Is(err, errors.ErrUnsupported) || !errors.As(err, &rerr) || rerr.Method != methodReviewStart {
		t.Fatalf("Review on a Codex without review/start = %v", err)
	}
	// The refusal left no turn starting: a message starts at once.
	s.start("then just look", turnOne)

	// Another error is the RPC error alone.
	s.w.frame(turnCompletedNote(turnOne, "completed"))
	s.until("the turn's end", endedTurn)
	go func() {
		_, err := s.Review(ctx, harness.ReviewTarget{Kind: harness.ReviewUncommitted})
		done <- err
	}()
	m = s.w.expect(methodReviewStart)
	s.w.frame(`{"id":` + string(m.ID) + `,"error":{"code":-32600,"message":"not a git repository"}}`)
	if err := <-done; errors.Is(err, errors.ErrUnsupported) || !errors.As(err, &rerr) {
		t.Fatalf("a review Codex refused otherwise = %v", err)
	}
}
