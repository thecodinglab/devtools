package harness

import "testing"

func TestACompletionPathIsRelativeToTheCwdAndNeverLeavesIt(t *testing.T) {
	for _, c := range []struct {
		cwd, base, p string
		dir          bool
		want         string
		ok           bool
	}{
		{"/w", "", "src/main.go", false, "src/main.go", true},
		{"/w", "/w", "src/", true, "src/", true},
		{"/w", "/w", "src", true, "src/", true},
		{"/w", "", "/w/a/b.go", false, "a/b.go", true},
		{"/w", "/w/sub", "c.go", false, "sub/c.go", true},
		{"/w", "/elsewhere", "c.go", false, "", false},
		{"/w", "", "/home/u/.claude/CLAUDE.md", false, "", false},
		{"/w", "", "../w2/x", false, "", false},
		{"/w", "", ".", true, "", false},
		{"/w", "", "", false, "", false},
		{"", "", "a/./b.go", false, "a/b.go", true},
		{"", "", "/abs/b.go", false, "", false},
		{"", "", "../b.go", false, "", false},
	} {
		got, ok := CompletionPath(c.cwd, c.base, c.p, c.dir)
		if got != c.want || ok != c.ok {
			t.Errorf("CompletionPath(%q, %q, %q, %v) = %q, %v, want %q, %v", c.cwd, c.base, c.p, c.dir, got, ok, c.want, c.ok)
		}
	}
}
