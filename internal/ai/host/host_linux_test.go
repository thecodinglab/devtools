package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/testkit"
)

func TestOnLinuxASocketTooLongForTheStateDirectoryGoesToTheRuntimeDirectory(t *testing.T) {
	// The runtime directory is the system's, 0700 and the user's, as
	// logind makes /run/user/<uid>; a short one of the test's stands in
	// for it. The state directory is long enough that no socket name fits
	// below it in the 107 bytes of a Linux sun_path.
	xdg := testkit.ShortTempDir(t)
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	o := options(t, newFakes())
	o.Dir = store.At(filepath.Join(t.TempDir(), strings.Repeat("s", store.MaxSocketPath), "ai"))
	h := start(t, o)

	dir := filepath.Join(xdg, "devtools", "ai")
	if filepath.Dir(h.Socket()) != dir {
		t.Fatalf("the socket is %q, want one in %s", h.Socket(), dir)
	}
	if len(h.Socket()) > store.MaxSocketPath {
		t.Fatalf("the socket path has %d bytes, more than %d", len(h.Socket()), store.MaxSocketPath)
	}
	for _, d := range []string{filepath.Join(xdg, "devtools"), dir} {
		fi, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s has mode %v, want a directory of mode 0700", d, fi.Mode())
		}
	}
	if _, err := os.Stat(o.Dir.Run()); err != nil {
		t.Fatalf("the run directory with the run file is missing: %v", err)
	}
	rf, err := store.ReadRunFile(o.Dir.RunPath(os.Getpid()))
	if err != nil || rf.Socket != h.Socket() {
		t.Fatalf("the run file names the socket %q (%v), want %s", rf.Socket, err, h.Socket())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := wire.Dial(ctx, h.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if w, err := cl.Hello(ctx); err != nil || w.Conversation != h.ID() {
		t.Fatalf("Hello over the runtime directory's socket = %+v, %v", w, err)
	}

	stop(t, h)
	if _, err := os.Lstat(h.Socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the socket in the runtime directory outlived the host")
	}
}
