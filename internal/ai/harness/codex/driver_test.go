package codex

import (
	"context"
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

func TestThreadStartAndEveryTurnStartPassNeverAndDangerFullAccess(t *testing.T) {
	s, thread := startWire(t, testDriver(), harness.Options{Cwd: "/w", Model: "gpt-6-luna", Effort: "low"})
	if thread.Params["approvalPolicy"] != "never" || thread.Params["sandbox"] != "danger-full-access" {
		t.Fatalf("thread/start = %s", thread.raw)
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
