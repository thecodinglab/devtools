package aitest

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// p0Recordings returns the transcripts recorded in P0, under
// internal/ai/harness/<harness>/testdata/p0. The stored claude
// transcripts (transcript-*.jsonl) are records of claude's own session
// files, not wire transcripts, and are left out.
func p0Recordings(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "harness", "*", "testdata", "p0", "*.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 30 {
		t.Fatalf("found %d P0 recordings, want the 30 of P0", len(files))
	}
	return files
}

func TestEveryP0RecordingParses(t *testing.T) {
	for _, path := range p0Recordings(t) {
		tr, err := Load(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if tr.Count(Client) == 0 {
			t.Errorf("%s: no client line", path)
		}
		if strings.Contains(path, "/claude/") && !strings.Contains(path, "mcp-server-side") {
			if len(tr.Argv) == 0 || tr.Argv[0] != "claude" || tr.Count(Exit) != 1 {
				t.Errorf("%s: argv %q, %d exit directives", path, tr.Argv, tr.Count(Exit))
			}
		}
	}
}

func TestTheTranscriptFormatKnowsItsDirectives(t *testing.T) {
	src := strings.Join([]string{
		`# a scenario`,
		`# {"argv":["codex","app-server"],"cwd":"/w"}`,
		`> {"id":1,"method":"initialize"}`,
		``,
		`# {"pace":"5ms"}`,
		`< {"id":1,"result":{}}`,
		`# stderr ERROR codex_core: rejected`,
		`# {"pause":"1s"}`,
		`# {"event":"start","pid":4000}`,
		`# {"eof":true}`,
		`# {"barrier":true}`,
		`# {"mcp":{"tool":"conversation_wait","arguments":{"refs":["$spawn.ref"]}},"as":"wait","expect":{"until":"done"}}`,
		`# {"exit":3}`,
	}, "\n")
	tr, err := Parse("t.ndjson", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, l := range tr.Lines {
		kinds = append(kinds, l.Kind.String())
	}
	if got := strings.Join(kinds, " "); got != "# argv > pace < stderr pause # eof barrier mcp exit" {
		t.Fatalf("kinds %s", got)
	}
	if tr.Argv[1] != "app-server" || tr.Cwd != "/w" || tr.Code != 3 {
		t.Fatalf("argv %q cwd %q code %d", tr.Argv, tr.Cwd, tr.Code)
	}
	if l := tr.Lines[3]; l.Delay != 5*time.Millisecond || l.N != 5 {
		t.Fatalf("pace line %+v", l)
	}
	if l := tr.Lines[5]; l.Text != "ERROR codex_core: rejected" {
		t.Fatalf("stderr line %+v", l)
	}
	if l := tr.Lines[2]; l.Text != `{"id":1,"method":"initialize"}` || l.N != 3 {
		t.Fatalf("client line %+v", l)
	}
	if c := tr.Lines[10].Call; c == nil || c.Server != "devtools" || c.Tool != "conversation_wait" || c.As != "wait" ||
		string(c.Arguments) != `{"refs":["$spawn.ref"]}` || string(c.Expect) != `{"until":"done"}` {
		t.Fatalf("mcp line %+v", tr.Lines[10].Call)
	}
	if tr, err := Parse("t.ndjson", strings.NewReader(`# {"mcp":{"server":"other","tool":"x"}}`)); err != nil ||
		tr.Lines[0].Call.Server != "other" || string(tr.Lines[0].Call.Arguments) != "{}" || tr.Lines[0].Call.Expect != nil {
		t.Fatalf("a bare mcp directive: %v %+v", err, tr)
	}

	for _, bad := range []string{
		"> {not json",
		"< ",
		"plain text",
		`# {"exit":"one"}`,
		`# {"pace":"soon"}`,
		`# {"argv":[]}`,
		`# {"eof":false}`,
		`# {"barrier":1}`,
		`# {"mcp":{}}`,
		`# {"mcp":{"tool":"x","arguments":[1]}}`,
		`# {"mcp":{"tool":"x","extra":1}}`,
		`# {"mcp":{"tool":"x"},"as":"Not a name"}`,
		// A misspelt key of an mcp directive is an error, not a comment
		// the fake would pass over without calling the tool.
		`# {"mcp":{"tool":"x"},"as":"wait","expct":{"until":"done"}}`,
		`# {"mpc":{"tool":"x"},"as":"wait","expect":{"until":"done"}}`,
		`# {"as":"wait"}`,
	} {
		if _, err := Parse("bad.ndjson", strings.NewReader("# ok\n"+bad+"\n")); err == nil || !strings.Contains(err.Error(), "bad.ndjson:2") {
			t.Errorf("%q: %v, want an error at line 2", bad, err)
		}
	}
}
