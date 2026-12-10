package index

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests never read the developer's sessions: every Claude is made
// over a temp HOME, and TestMain points HOME at an empty directory of its
// own besides, so that nothing that slipped through to the environment
// finds ~/.claude.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "index-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// The project directory the fixtures write their sessions into, named as
// Claude names the directory of /private/tmp/p0claude-w1.
const testProject = "-private-tmp-p0claude-w1"

// projectDir makes <home>/.claude/projects/<project> and returns it.
func projectDir(t *testing.T, home, project string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeSession writes the lines, each followed by a newline, as the
// session id of the project, and returns its path.
func writeSession(t *testing.T, home, project, id string, lines ...string) string {
	t.Helper()
	path := filepath.Join(projectDir(t, home, project), id+".jsonl")
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(l)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// jsonLine marshals v to one line.
func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// userLine is a user record of Claude's with a prompt typed in cwd on
// branch; its "type" follows other keys, as in Claude's own records.
func userLine(t *testing.T, cwd, branch, prompt string) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"parentUuid": nil, "isSidechain": false, "promptId": "p",
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": prompt},
		"timestamp": "2026-01-01T00:00:00.000Z",
		"cwd":       cwd, "sessionId": "s", "gitBranch": branch,
	})
}

// assistantLine is an assistant record with the given content blocks.
func assistantLine(t *testing.T, cwd, branch string, blocks ...map[string]any) string {
	t.Helper()
	return jsonLine(t, map[string]any{
		"parentUuid": "p", "isSidechain": false,
		"message":   map[string]any{"role": "assistant", "content": blocks},
		"type":      "assistant",
		"timestamp": "2026-01-01T00:00:01.000Z",
		"cwd":       cwd, "sessionId": "s", "gitBranch": branch,
	})
}

// titleLine is a title record: custom-title, ai-title, last-prompt or
// summary, with its value in the field Claude uses for it.
func titleLine(t *testing.T, kind, value string) string {
	t.Helper()
	field := map[string]string{
		"custom-title": "customTitle", "ai-title": "aiTitle",
		"last-prompt": "lastPrompt", "summary": "summary",
	}[kind]
	if field == "" {
		t.Fatalf("no title record %q", kind)
	}
	return jsonLine(t, map[string]any{"type": kind, field: value, "sessionId": "s"})
}

// paddedLine is a record of type typ that is n bytes long, its padding in
// a string after the type, as Claude's large attachment records are.
func paddedLine(t *testing.T, typ string, n int) string {
	t.Helper()
	head := `{"type":"` + typ + `","sessionId":"s","attachment":{"pad":"`
	tail := `"}}`
	if n < len(head)+len(tail) {
		t.Fatalf("a line of %d bytes cannot hold a %s record", n, typ)
	}
	return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
}
