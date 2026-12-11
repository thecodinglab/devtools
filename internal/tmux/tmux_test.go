package tmux

import (
	"strings"
	"testing"
)

func TestParseSessionList(t *testing.T) {
	got, err := parseSessionList("work\t1\t0\nops\t2\t1\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []Session{
		{Name: "work", Windows: 1, Attached: false},
		{Name: "ops", Windows: 2, Attached: true},
	}
	if len(got) != len(want) {
		t.Fatalf("sessions = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("session %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}

func TestVersionReadsReleasesNextBuildsAndLetteredOnes(t *testing.T) {
	for _, c := range []struct {
		out    string
		want   Release
		recent bool // at least 3.2, the release whose new-session takes -e
	}{
		{"tmux 3.8\n", Release{3, 8}, true},
		{"tmux next-3.9\n", Release{3, 9}, true},
		{"tmux 3.2a\n", Release{3, 2}, true},
		{"tmux 3.10\n", Release{3, 10}, true},
		{"tmux 4.0-rc\n", Release{4, 0}, true},
		{"tmux 3.1c\n", Release{3, 1}, false},
		{"tmux 2.9\n", Release{2, 9}, false},
	} {
		got, err := parseVersion(c.out)
		if err != nil || got != c.want {
			t.Errorf("parseVersion(%q) = %v, %v; want %v", c.out, got, err, c.want)
			continue
		}
		if got.AtLeast(3, 2) != c.recent {
			t.Errorf("%v.AtLeast(3, 2) = %v, want %v", got, !c.recent, c.recent)
		}
	}
	for _, out := range []string{"", "tmux", "tmux master", "tmux openbsd-7.5", "screen 4.09", "tmux 3", "tmux .8", "tmux +3.8", "tmux 3.x", "tmux 3.8 extra", "tmux 123456.1"} {
		if got, err := parseVersion(out); err == nil {
			t.Errorf("parseVersion(%q) = %v, want an error", out, got)
		}
	}
	if !(Release{4, 0}).AtLeast(3, 2) || (Release{3, 1}).AtLeast(3, 2) || !(Release{3, 2}).AtLeast(3, 2) {
		t.Error("AtLeast does not order by major, then minor")
	}
}

func TestAProgramOfOneWordOrAMalformedVariableIsRefusedBeforeTmuxRuns(t *testing.T) {
	// PATH holds no tmux: an error here comes from the check, not from a
	// tmux that was run.
	t.Setenv("PATH", t.TempDir())
	if _, err := NewWindow("=s", "/", nil, []string{"/bin/prog"}, nil); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Errorf("NewWindow of one word = %v, want the refusal of a program a shell would run", err)
	}
	if _, err := SplitWindow("%1", "/", []string{"NOEQUALS"}, []string{"/bin/prog", "x"}, nil); err == nil || !strings.Contains(err.Error(), "K=V") {
		t.Errorf("SplitWindow with a variable without = is %v, want its refusal", err)
	}
	if _, err := NewSessionRunning("s", "/", nil, nil, nil); err == nil {
		t.Error("NewSessionRunning without a program succeeded")
	}
}

func TestLiteralWordEscapesOnlyATrailingSemicolonAndLiteralDirEveryHash(t *testing.T) {
	for in, want := range map[string]string{
		"plain":   "plain",
		"a;":      `a\;`,
		";":       `\;`,
		`a\;`:     `a\\;`, // read back as a\;
		"a;b":     "a;b",
		"#{x}":    "#{x}",
		"":        "",
		"semi;;":  `semi;\;`,
		"-e":      "-e",
		"=name::": "=name::",
	} {
		if got := literalWord(in); got != want {
			t.Errorf("literalWord(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"/a/b":               "/a/b",
		"/a/#{session_name}": "/a/##{session_name}",
		"/a/##":              "/a/####",
		"/a/#b;":             `/a/##b\;`,
	} {
		if got := literalDir(in); got != want {
			t.Errorf("literalDir(%q) = %q, want %q", in, got, want)
		}
	}
}
