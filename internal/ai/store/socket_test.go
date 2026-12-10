package store

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/testkit"
)

func TestTheSocketKeyIsTwelveCharactersWhateverTheIdLength(t *testing.T) {
	keys := map[string]bool{}
	for _, id := range []string{"", "x", NewID(), NewID(), strings.Repeat("long", 10000)} {
		k := Key(id)
		if len(k) != KeyLen {
			t.Fatalf("Key(%d bytes) = %q, %d characters", len(id), k, len(k))
		}
		for _, c := range k {
			if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
				t.Fatalf("Key = %q, not lower-case base32", k)
			}
		}
		keys[k] = true
	}
	if len(keys) != 5 {
		t.Fatalf("five ids gave %d keys", len(keys))
	}
	id := NewID()
	if Key(id) != Key(id) {
		t.Fatal("Key is not a function of the id")
	}
	if got := SocketName("abcdefghijkl", 42); got != "abcdefghijkl.42.sock" {
		t.Fatalf("SocketName = %q", got)
	}
}

// listenAt makes a unix socket at path and closes its listener when the
// test ends, leaving the file.
func listenAt(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { l.Close() })
}

func TestAStaleSocketCleanupNeverRemovesItsReplacement(t *testing.T) {
	dir := testkit.ShortTempDir(t)
	key := Key(NewID())
	// The old host listened at generation 1; its replacement listens at
	// generation 2. A late cleanup of the old socket, by the old host
	// finishing its stop or by the new host clearing what the run file
	// names, removes generation 1 only.
	listenAt(t, filepath.Join(dir, SocketName(key, 1)))
	listenAt(t, filepath.Join(dir, SocketName(key, 2)))
	if err := RemoveSocket(dir, key, 1); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSocket(dir, key, 1); err != nil {
		t.Fatalf("removing a removed socket: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, SocketName(key, 1))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale socket is still there: %v", err)
	}
	c, err := net.Dial("unix", filepath.Join(dir, SocketName(key, 2)))
	if err != nil {
		t.Fatalf("the replacement is gone: %v", err)
	}
	c.Close()
	// A file that is not a socket is never removed by its name.
	plain := filepath.Join(dir, SocketName(key, 3))
	os.WriteFile(plain, nil, 0o600)
	if err := RemoveSocket(dir, key, 3); err == nil {
		t.Fatal("RemoveSocket removed a plain file")
	}
}

func TestTheRunDirectoryIs0700AndTheSocket0600(t *testing.T) {
	// The socket itself is made by the host; here the directory, which
	// Path makes and narrows.
	d := At(filepath.Join(testkit.ShortTempDir(t), "ai"))
	if err := os.MkdirAll(d.Run(), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := d.Sockets().Path(Key(NewID()), 1)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(p) != d.Run() {
		t.Fatalf("a short path went to %s", p)
	}
	fi, err := os.Stat(d.Run())
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the run directory has mode %v (%v)", fi.Mode(), err)
	}
}

// longRun returns a run directory whose socket paths are longer than the
// platform allows.
func longRun(t *testing.T) string {
	return filepath.Join(t.TempDir(), strings.Repeat("r", 110))
}

func TestATooLongPathFallsBackAndAnUnsafeFallbackDirectoryIsRefused(t *testing.T) {
	uid := os.Getuid()
	key := Key(NewID())
	sub := filepath.Join(fmt.Sprintf("devtools-%d", uid), "ai")
	fresh := func(t *testing.T) Sockets {
		return Sockets{Run: longRun(t), FallbackRoot: testkit.ShortTempDir(t), FallbackSub: sub, Max: MaxSocketPath, UID: uid}
	}

	t.Run("falls back", func(t *testing.T) {
		s := fresh(t)
		p, err := s.Path(key, 7)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(s.FallbackRoot, sub, SocketName(key, 7)); p != want {
			t.Fatalf("Path = %s, want %s", p, want)
		}
		for _, dir := range []string{filepath.Join(s.FallbackRoot, filepath.Dir(sub)), filepath.Dir(p)} {
			fi, err := os.Lstat(dir)
			if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
				t.Fatalf("%s: %v %v", dir, fi.Mode(), err)
			}
		}
		if _, err := os.Stat(s.Run); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the long run directory was made anyway")
		}
		// A second start finds the directories it made and takes them.
		if _, err := s.Path(key, 8); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("another owner", func(t *testing.T) {
		s := fresh(t)
		s.UID = uid + 1
		if _, err := s.Path(key, 1); !errors.Is(err, ErrNoEndpoint) {
			t.Fatalf("Path in a directory of another uid = %v", err)
		}
	})

	t.Run("a wider mode", func(t *testing.T) {
		s := fresh(t)
		if err := os.Mkdir(filepath.Join(s.FallbackRoot, filepath.Dir(sub)), 0o755); err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(s.FallbackRoot, filepath.Dir(sub)), 0o755)
		if _, err := s.Path(key, 1); !errors.Is(err, ErrNoEndpoint) {
			t.Fatalf("Path in a 0755 directory = %v", err)
		}
		fi, _ := os.Stat(filepath.Join(s.FallbackRoot, filepath.Dir(sub)))
		if fi.Mode().Perm() != 0o755 {
			t.Fatal("the unsafe directory was changed")
		}
	})

	t.Run("a symlink", func(t *testing.T) {
		s := fresh(t)
		elsewhere := testkit.ShortTempDir(t)
		os.Chmod(elsewhere, 0o700)
		if err := os.Mkdir(filepath.Join(s.FallbackRoot, filepath.Dir(sub)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, filepath.Join(s.FallbackRoot, sub)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Path(key, 1); !errors.Is(err, ErrNoEndpoint) {
			t.Fatalf("Path through a symlink = %v", err)
		}
	})

	t.Run("relative or none", func(t *testing.T) {
		s := fresh(t)
		s.FallbackRoot = "tmp"
		if _, err := s.Path(key, 1); !errors.Is(err, ErrNoEndpoint) {
			t.Fatalf("Path with a relative fallback = %v", err)
		}
		s.FallbackRoot = ""
		if _, err := s.Path(key, 1); !errors.Is(err, ErrNoEndpoint) {
			t.Fatalf("Path without a fallback = %v", err)
		}
	})
}

func TestNoEndpointWhenEvenTheFallbackIsTooLong(t *testing.T) {
	root := testkit.ShortTempDir(t)
	s := Sockets{Run: longRun(t), FallbackRoot: root, FallbackSub: strings.Repeat("f", 100), Max: MaxSocketPath, UID: os.Getuid()}
	if _, err := s.Path(Key(NewID()), 1); !errors.Is(err, ErrNoEndpoint) {
		t.Fatalf("Path = %v, want ErrNoEndpoint", err)
	}
	if names, _ := os.ReadDir(root); len(names) != 0 {
		t.Fatalf("a fallback that cannot be used was made: %v", names)
	}
}

func TestTheRealPlacementIsTheRunDirectoryThenTheFallbackOfThePlatform(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	s := At("/state/ai").Sockets()
	if s.Run != "/state/ai/run" || s.Max != MaxSocketPath || s.UID != os.Getuid() {
		t.Fatalf("Sockets = %+v", s)
	}
	if MaxSocketPath != 103 && MaxSocketPath != 107 {
		t.Fatalf("MaxSocketPath = %d, want 103 (macOS) or 107 (Linux)", MaxSocketPath)
	}
	linux := s.FallbackRoot == "/run/user/1000" && s.FallbackSub == filepath.Join("devtools", "ai")
	mac := s.FallbackRoot == "/tmp" && s.FallbackSub == filepath.Join(fmt.Sprintf("devtools-%d", os.Getuid()), "ai")
	if MaxSocketPath == 107 && !linux || MaxSocketPath == 103 && !mac {
		t.Fatalf("the fallback is %s/%s", s.FallbackRoot, s.FallbackSub)
	}
}
