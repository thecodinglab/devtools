package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"devtools/internal/ai/harness"
	"devtools/internal/testkit"
)

func TestSessionFilesAre0600InA0700DirectoryAndRemovedWithTheirSession(t *testing.T) {
	d := testDir(t)
	id := NewID()
	f, err := d.SessionFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.SessionFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	path, err := f.Write(harness.FileInstructions, []byte("carried"))
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := f.Write(harness.FileMCPConfig, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := other.Write(harness.FileInstructions, []byte("another session"))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(path) || filepath.Dir(path) != d.MCP() || !strings.HasPrefix(filepath.Base(path), Key(id)+".") {
		t.Fatalf("the file is at %s, want one named with the key %s in %s", path, Key(id), d.MCP())
	}
	if path == theirs {
		t.Fatalf("two sessions wrote the same file %s", path)
	}
	fi, err := os.Stat(d.MCP())
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the directory has mode %v (%v)", fi.Mode(), err)
	}
	for _, p := range []string{path, mcp} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v (%v)", p, fi.Mode(), err)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "carried" {
		t.Fatalf("the file holds %q", b)
	}
	if _, err := f.Write(harness.FileInstructions, []byte("again")); err == nil {
		t.Fatal("a session wrote the same kind twice")
	}
	if _, err := f.Write("../escape", nil); err == nil {
		t.Fatal("a kind with a path in it was written")
	}

	if err := f.Remove(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, mcp} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s outlived its session (%v)", p, err)
		}
	}
	if _, err := os.Lstat(theirs); err != nil {
		t.Fatalf("the other session's file went with the first: %v", err)
	}
	if _, err := f.Write("other", nil); err == nil {
		t.Fatal("a removed session wrote a file")
	}
}

func TestTheNextHostRemovesLeftoverSessionFiles(t *testing.T) {
	d := testDir(t)
	id, otherID := NewID(), NewID()
	var left []string
	for range 2 {
		f, err := d.SessionFiles(id)
		if err != nil {
			t.Fatal(err)
		}
		p, err := f.Write(harness.FileMCPConfig, []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		left = append(left, p)
	}
	of, err := d.SessionFiles(otherID)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := of.Write(harness.FileMCPConfig, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	// A directory named like a file of the conversation is not a file of
	// it.
	dir := filepath.Join(d.MCP(), Key(id)+".dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	n, err := d.RemoveSessionFiles(id)
	if err != nil || n != len(left) {
		t.Fatalf("RemoveSessionFiles removed %d (%v), want %d", n, err, len(left))
	}
	for _, p := range left {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the leftover %s is still there (%v)", p, err)
		}
	}
	for _, p := range []string{keep, dir} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%s of another conversation went too: %v", p, err)
		}
	}
	if n, err := At(filepath.Join(t.TempDir(), "none")).RemoveSessionFiles(id); n != 0 || err != nil {
		t.Fatalf("RemoveSessionFiles without a directory = %d, %v", n, err)
	}
}

// helperFullVolume writes a session file larger than the file size limit
// it sets itself, which fails the write after its first bytes as a full
// volume does, and exits 0 when Write failed and left no file behind. Its
// argument is the state directory.
const helperFullVolume = "ai-store-full-volume"

func runFullVolume(args []string) int {
	// Go ignores SIGXFSZ, so a write past the limit fails with EFBIG
	// after writing what fits.
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1 << 10, Max: 1 << 10}); err != nil {
		fmt.Println("setrlimit:", err)
		return 2
	}
	d := At(args[0])
	f, err := d.SessionFiles(NewID())
	if err != nil {
		fmt.Println(err)
		return 2
	}
	if path, err := f.Write(harness.FileInstructions, make([]byte, 64<<10)); err == nil {
		fmt.Println("the write past the limit succeeded:", path)
		return 1
	}
	entries, err := os.ReadDir(d.MCP())
	if err != nil {
		fmt.Println(err)
		return 2
	}
	for _, e := range entries {
		fmt.Println("left behind:", e.Name())
	}
	if len(entries) > 0 || len(f.Paths()) > 0 {
		return 1
	}
	return 0
}

func TestASessionFileWrittenInPartIsRemoved(t *testing.T) {
	d := testDir(t)
	argv, env := testkit.HelperCommand(helperFullVolume, d.Root())
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = testkit.CleanEnv(t.TempDir(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the write that failed part way: %v\n%s", err, out)
	}
}
