package index

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCanonicalResolvesPrivateTmpAndKeepsADeletedPathAsWritten(t *testing.T) {
	// macOS: /tmp is a symlink to /private/tmp, which harnesses report
	// in either spelling.
	if runtime.GOOS == "darwin" {
		if got := Canonical("/tmp"); got != "/private/tmp" {
			t.Errorf("Canonical(/tmp) = %q, want /private/tmp", got)
		}
		if got := Canonical("/tmp/"); got != "/private/tmp" {
			t.Errorf("Canonical(/tmp/) = %q, want /private/tmp", got)
		}
	}

	// Everywhere: a symlinked directory resolves to its target, made
	// canonical itself (t.TempDir is under /private/var on macOS).
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if got := Canonical(link + "/./"); got != want {
		t.Errorf("Canonical(link) = %q, want %q", got, want)
	}
	if got := Canonical(real); got != want {
		t.Errorf("Canonical(real) = %q, want %q", got, want)
	}

	// A path that no longer exists stays as written, only cleaned: its
	// parent's symlinks are not resolved either.
	gone := filepath.Join(link, "worktree")
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if got := Canonical(link + "//worktree/sub/.."); got != gone {
		t.Errorf("Canonical of a deleted path = %q, want %q as written", got, gone)
	}
	if got := Canonical("/no/such/dir/../x/"); got != "/no/such/x" {
		t.Errorf("Canonical(/no/such/dir/../x/) = %q, want /no/such/x", got)
	}
	if got := Canonical(""); got != "" {
		t.Errorf(`Canonical("") = %q, want ""`, got)
	}
}
