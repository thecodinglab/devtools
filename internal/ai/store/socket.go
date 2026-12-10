package store

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// KeyLen is the length of a socket key.
const KeyLen = 12

// Key returns the socket key of the conversation id: the first twelve
// characters of the base32 (lower case, no padding) SHA-256 of the id. The
// length of a socket path therefore does not depend on the id; 60 bits
// make two conversations of one machine share a key practically never,
// and a shared key would still differ in its run file.
func Key(id string) string {
	sum := sha256.Sum256([]byte(id))
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	return strings.ToLower(enc[:KeyLen])
}

// SocketName returns <key>.<gen>.sock. gen grows with every start of a
// host of the conversation, so the socket of a new host never has the
// name of an old one, and removing a stale socket by its name never
// removes its replacement.
func SocketName(key string, gen uint64) string {
	return key + "." + strconv.FormatUint(gen, 10) + ".sock"
}

// MaxSocketPath is the longest unix socket path of this platform: sun_path
// less its terminating NUL, 103 bytes on macOS (verified in P0) and 107 on
// Linux.
var MaxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// ErrNoEndpoint is returned when a conversation can have no endpoint: its
// socket path is too long even in the fallback directory, or the fallback
// directory is not safe. Such a conversation cannot be attached or waited
// on; the tools say so.
var ErrNoEndpoint = errors.New("store: no endpoint")

// Sockets says where the endpoint of a host goes. Run is the first
// choice, <state>/ai/run. A path longer than Max moves to the fallback
// directory FallbackRoot/FallbackSub: on Linux $XDG_RUNTIME_DIR/devtools/ai,
// on macOS, where that variable is unset and $TMPDIR is longer than the
// state directory, /tmp/devtools-<uid>/ai. Every directory of FallbackSub
// is checked the way internal/remote checks its control directory: an
// absolute path, looked at with Lstat (not a symlink), a directory, owned
// by UID, mode 0700. FallbackRoot itself (/tmp, the runtime directory) is
// the system's and is not checked.
type Sockets struct {
	Run          string
	FallbackRoot string // "" for no fallback
	FallbackSub  string
	Max          int
	UID          int
}

// Sockets returns the socket placement of this state directory on this
// platform.
func (d Dir) Sockets() Sockets {
	uid := os.Getuid()
	s := Sockets{Run: d.Run(), Max: MaxSocketPath, UID: uid}
	if x := os.Getenv("XDG_RUNTIME_DIR"); runtime.GOOS == "linux" && x != "" && filepath.IsAbs(x) {
		s.FallbackRoot, s.FallbackSub = filepath.Clean(x), filepath.Join("devtools", "ai")
	} else {
		s.FallbackRoot, s.FallbackSub = "/tmp", filepath.Join(fmt.Sprintf("devtools-%d", uid), "ai")
	}
	return s
}

// Path returns the socket path of key and gen, creating its directory:
// in Run when the path fits Max, else in the fallback directory, else an
// error matching ErrNoEndpoint. A fallback directory that is not safe is
// ErrNoEndpoint as well; nothing is ever put there.
func (s Sockets) Path(key string, gen uint64) (string, error) {
	name := SocketName(key, gen)
	if p := filepath.Join(s.Run, name); len(p) <= s.Max {
		if err := ownDir(s.Run); err != nil {
			return "", err
		}
		return p, nil
	}
	if s.FallbackRoot == "" || !filepath.IsAbs(s.FallbackRoot) || s.FallbackSub == "" || filepath.IsAbs(s.FallbackSub) {
		return "", fmt.Errorf("%w: the socket path in %s is longer than %d bytes and there is no fallback", ErrNoEndpoint, s.Run, s.Max)
	}
	dir := filepath.Join(s.FallbackRoot, s.FallbackSub)
	p := filepath.Join(dir, name)
	if len(p) > s.Max {
		return "", fmt.Errorf("%w: the socket path is longer than %d bytes in %s too", ErrNoEndpoint, s.Max, dir)
	}
	if err := privateDirs(s.FallbackRoot, s.FallbackSub, s.UID); err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoEndpoint, err)
	}
	return p, nil
}

// privateDirs creates every directory of sub below root that is missing,
// mode 0700, and checks every one of them with Lstat: a directory, not a
// symlink, owned by uid, mode exactly 0700. A directory that fails is
// left as it is: it may be someone else's.
func privateDirs(root, sub string, uid int) error {
	dir := root
	for _, part := range strings.Split(filepath.Clean(sub), string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("store: the fallback directory %q is not plain", sub)
		}
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("store: %s is not a directory", dir)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != uid {
			return fmt.Errorf("store: %s belongs to another user", dir)
		}
		if fi.Mode().Perm() != 0o700 {
			return fmt.Errorf("store: %s has mode %v, not 0700", dir, fi.Mode().Perm())
		}
	}
	return nil
}

// RemoveSocket removes the socket of key and gen from dir when it is a
// socket. It removes that one name only, never another generation's.
func RemoveSocket(dir, key string, gen uint64) error {
	p := filepath.Join(dir, SocketName(key, gen))
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("store: %s is not a socket", p)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
