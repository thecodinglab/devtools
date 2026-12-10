package claude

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

func TestTheArgvPassesBypassPermissionsExplicitly(t *testing.T) {
	got := Argv("claude", harness.Options{Cwd: "/w"})
	want := []string{
		"claude", "-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--permission-prompt-tool", "stdio",
		"--permission-mode", "bypassPermissions",
		"--replay-user-messages",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
	// The mode is passed as a flag and its value, whatever the options say.
	for _, o := range []harness.Options{{}, {Model: "haiku"}, {Resume: "s"}, {Effort: "high", Fork: true}} {
		argv := Argv("claude", o)
		i := slices.Index(argv, "--permission-mode")
		if i < 0 || i+1 >= len(argv) || argv[i+1] != "bypassPermissions" {
			t.Fatalf("argv of %+v lacks --permission-mode bypassPermissions: %q", o, argv)
		}
	}
}

func TestResumeAddsTheSessionToTheArgv(t *testing.T) {
	argv := Argv("/bin/claude", harness.Options{Resume: "00000000-0000-4000-8000-000000000004", Model: "haiku"})
	tail := argv[len(argv)-4:]
	if want := []string{"--resume", "00000000-0000-4000-8000-000000000004", "--model", "haiku"}; !slices.Equal(tail, want) {
		t.Fatalf("argv ends in %q, want %q", tail, want)
	}
	if argv[0] != "/bin/claude" {
		t.Fatalf("argv[0] = %q", argv[0])
	}
	if slices.Contains(Argv("claude", harness.Options{}), "--resume") {
		t.Fatal("a new session is started with --resume")
	}
}

func TestProbeReadsVersionModelsAndPidFromInitialize(t *testing.T) {
	tr, err := aitest.Load("testdata/probe.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	r := aitest.NewReplay(t, tr, tr)
	d := testDriver()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := d.Probe(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "2.1.336" || !info.LoggedIn || info.Provisional {
		t.Fatalf("Probe = %+v", info)
	}
	i := slices.IndexFunc(info.Models, func(m harness.Model) bool { return m.ID == "haiku" })
	if i < 0 || !slices.Equal(info.Models[i].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("the models of the probe: %+v", info.Models)
	}
	if argv := r.Last().Argv(); !slices.Contains(argv, "bypassPermissions") || slices.Contains(argv, "--resume") {
		t.Fatalf("the probe ran %q", argv)
	}

	// A session takes the same answer for its info: the pid is claude's
	// own, from initialize.
	s, err := d.Start(ctx, r, harness.Options{Cwd: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.Info()
	if got.Version != "2.1.336" || got.Pid != 4000 || got.Harness != harness.Claude || got.Cwd != "/w" {
		t.Fatalf("Info = %+v", got)
	}
	if !slices.ContainsFunc(got.Commands, func(c harness.Command) bool { return c.Name == "compact" && c.Args != "" }) {
		t.Fatalf("the commands of the session: %+v", got.Commands)
	}
}

// versionTranscript is a claude that answers initialize with a version.
func versionTranscript(t *testing.T, version string) *aitest.Transcript {
	t.Helper()
	text := strings.Join([]string{
		`> {"type":"control_request","request_id":"req_0001","request":{"subtype":"initialize"}}`,
		fmt.Sprintf(`< {"type":"control_response","response":{"subtype":"success","request_id":"req_0001","response":{"commands":[],"models":[],"pid":4000,"claude_code_version":%q}}}`, version),
		`# {"eof":true}`,
		`# {"exit":0}`,
	}, "\n")
	tr, err := aitest.Parse(version+".ndjson", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestProbeRefusesAVersionBelowTheMinimumAndMarksANewerOneProvisional(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := testDriver()

	old := versionTranscript(t, "2.1.335")
	_, err := d.Probe(ctx, aitest.NewReplay(t, old))
	var verr *harness.VersionError
	if !errors.As(err, &verr) || verr.Got.String() != "2.1.335" || verr.Min.String() != MinVersion {
		t.Fatalf("Probe of 2.1.335 = %v, want a VersionError", err)
	}
	// Start refuses it too, and ends the harness.
	r := aitest.NewReplay(t, old)
	if _, err := d.Start(ctx, r, harness.Options{}); !errors.As(err, &verr) {
		t.Fatalf("Start of 2.1.335 = %v, want a VersionError", err)
	}

	info, err := d.Probe(ctx, aitest.NewReplay(t, versionTranscript(t, "2.2.0")))
	if err != nil || !info.Provisional || info.Version != "2.2.0" {
		t.Fatalf("Probe of 2.2.0 = %+v, %v; want it provisional", info, err)
	}
	if info, err := d.Probe(ctx, aitest.NewReplay(t, versionTranscript(t, TestedVersion))); err != nil || info.Provisional {
		t.Fatalf("Probe of the tested version = %+v, %v", info, err)
	}

	// A session of a newer claude says so in a notice.
	s, err := d.Start(ctx, aitest.NewReplay(t, versionTranscript(t, "2.2.0")), harness.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	evs := aitest.Collect(t, s.Events(), 5*time.Second)
	if !slices.ContainsFunc(evs, func(ev harness.Event) bool {
		return ev.Notice != nil && ev.Notice.Code == harness.NoticeProvisional && ev.Notice.Text == "2.2.0"
	}) {
		t.Fatalf("no provisional notice in %s", eventsText(evs))
	}
}
