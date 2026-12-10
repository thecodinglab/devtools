package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// After IsolateGit a git sees no setting of the developer: only the test
// identity in the global scope and the repository's own settings. The
// developer here signs every commit with a signer that always refuses, as
// an ssh agent does for a session without a terminal; a commit made
// without any -c of its own still succeeds and carries no signature. The
// developer also has a global ignore file that ignores *.txt and a global
// attributes file that gives every file an attribute, where git looks for
// them without any setting ($XDG_CONFIG_HOME/git): a.txt is still added and
// has no attribute.
func TestAGitAfterIsolateGitReadsNoConfigurationOfTheDeveloper(t *testing.T) {
	// t.Setenv restores, when the test ends, every variable IsolateGit
	// changes.
	for _, kv := range os.Environ() {
		if name, value, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, value)
		}
	}
	developer := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(developer, []byte("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", developer)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "tag.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte("*.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "attributes"), []byte("* developer=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := IsolateGit(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	git("init", "-b", "main")
	for _, line := range strings.Split(strings.TrimSpace(git("config", "--list", "--show-scope")), "\n") {
		scope, setting, _ := strings.Cut(line, "\t")
		switch scope {
		case "local":
		case "global":
			switch key, _, _ := strings.Cut(setting, "="); key {
			case "user.name", "user.email", "core.excludesfile", "core.attributesfile":
			default:
				t.Errorf("git sees the global setting %q, want only the test's own", setting)
			}
		default:
			t.Errorf("git sees %q from the %s scope, want only global and local", setting, scope)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	if attrs := git("check-attr", "-a", "a.txt"); attrs != "" {
		t.Errorf("a.txt has the developer's attributes:\n%s", attrs)
	}
	git("commit", "-m", "unsigned")
	if commit := git("cat-file", "commit", "HEAD"); strings.Contains(commit, "gpgsig") {
		t.Fatalf("the commit is signed:\n%s", commit)
	}
}
