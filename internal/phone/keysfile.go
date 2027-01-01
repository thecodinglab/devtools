package phone

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/ui"
)

// authorized_keys. devtools adds and removes whole lines of its own and
// keeps every other byte: the comments, the order, the line breaks, the
// mode, and a symlink on the way to the file. The file is replaced by a
// rename in the directory where it really lies, so that sshd never reads
// half of one.
//
// Every edit of devtools is made under LockFile. Others who edit the file
// know no lock: the new file is written down to the disk first, then the old
// one is read once more, and an edit made meanwhile is taken in. Between
// that read and the rename nothing is done, but no system call compares and
// renames in one, so an edit that lands exactly there, some microseconds, is
// lost; so is what an editor that opened the file before the rename writes
// into it afterwards. A key somebody removes in that moment by hand can so
// come back. No phone does: devices.json refuses it whatever its line says.

// storeDir is where Nix keeps what nobody may write; tests replace it.
var storeDir = "/nix/store"

// maxKeys bounds an authorized_keys file, in bytes.
const maxKeys = 4 << 20

// errNix is an authorized_keys that leads into the Nix store.
var errNix = errors.New("the file lies in the Nix store")

func inStore(path string) bool { return path == storeDir || strings.HasPrefix(path, storeDir+"/") }

// keysFile is the file the key lines go to: the second one of sshd
// (phonewire.KeysFile) once the user made it, which is how they say that
// sshd reads it, else ~/.ssh/authorized_keys. One that leads into the Nix
// store is errNix, wrapped in the explanation.
func (d Dir) keysFile(home string) (string, error) {
	second := d.path(phonewire.KeysFile)
	if fi, err := os.Stat(second); err == nil && fi.Mode().IsRegular() {
		return second, nil
	}
	first := filepath.Join(home, ".ssh", "authorized_keys")
	real, err := resolveFile(first)
	if err != nil {
		return "", err
	}
	if inStore(real) {
		return "", &wrapped{ui.Phone("nix-keys", first, second), errNix}
	}
	return first, nil
}

// wrapped is an error with words of its own.
type wrapped struct {
	text string
	err  error
}

func (w *wrapped) Error() string { return w.text }
func (w *wrapped) Unwrap() error { return w.err }

// resolveFile is path with its symlinks resolved. Its last part, or its
// directory, need not exist.
func resolveFile(path string) (string, error) {
	for range 40 {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, filepath.Base(path))
		to, err := os.Readlink(path)
		if err != nil { // no symlink, or nothing there
			return path, nil
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(dir, to)
		}
		path = to
	}
	return "", fmt.Errorf("%s: too many symbolic links", path)
}

// editKeys replaces the file at path with what edit makes of its lines,
// each with its line break, and writes nothing when that is the same
// bytes. A file somebody else changes meanwhile is read again.
func (d Dir) editKeys(path string, edit func(lines []string) []string) error {
	return d.locked(func() error { return editFile(path, edit) })
}

// keysWritten is called when the new file lies beside the old one; tests
// edit the old one then.
var keysWritten = func() {}

func editFile(path string, edit func(lines []string) []string) error {
	real, err := resolveFile(path)
	if err != nil {
		return err
	}
	if inStore(real) {
		return &wrapped{ui.Phone("nix-keys-write", path), errNix}
	}
	for range 5 {
		old, exists, err := readBounded(real, maxKeys)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if exists {
			fi, err := os.Stat(real)
			if err != nil {
				return err
			}
			mode = fi.Mode().Perm()
		} else if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
			return err
		}
		var lines []string
		for l := range strings.Lines(string(old)) {
			lines = append(lines, l)
		}
		now := strings.Join(edit(lines), "")
		if now == string(old) {
			return nil
		}
		next, err := writeBeside(real, []byte(now), mode)
		if err != nil {
			return err
		}
		keysWritten()
		if again, still, err := readBounded(real, maxKeys); err != nil || still != exists || !bytes.Equal(again, old) {
			os.Remove(next)
			continue
		}
		return replace(real, next)
	}
	return fmt.Errorf("%s changes all the time", path)
}

// addKeyLine adds line, without its line break, at the end of the file.
func (d Dir) addKeyLine(path, line string) error {
	return d.editKeys(path, func(lines []string) []string {
		if n := len(lines); n > 0 && !strings.HasSuffix(lines[n-1], "\n") {
			lines[n-1] += "\n"
		}
		return append(lines, line+"\n")
	})
}

// removeKeyLines removes the lines ours picks. Only a line that runs
// devtools phone is ever asked about. A file that is not there holds none.
func (d Dir) removeKeyLines(path string, ours func(line string) bool) (removed int, err error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	err = d.editKeys(path, func(lines []string) []string {
		removed = 0
		var kept []string
		for _, l := range lines {
			if t := strings.TrimSpace(l); !strings.HasPrefix(t, "#") && strings.Contains(t, " phone ") && ours(t) {
				removed++
				continue
			}
			kept = append(kept, l)
		}
		return kept
	})
	return removed, err
}

// deviceLine picks the lines of the device id, pairingLine those of any
// throwaway key.
func deviceLine(id string) func(string) bool {
	return func(l string) bool { return strings.Contains(l, " phone --device "+id+`"`) }
}

func pairingLine(l string) bool { return strings.Contains(l, " phone enroll --pairing ") }

// The two lines (docs/mobile-protocol.md, sections 2 and 4). program and
// from were checked: no quote, no backslash, nothing a shell reads.

func keyLine(program, from, id, name string, sshKey []byte) string {
	opts := "restrict,"
	if from != "" {
		opts += `from="` + from + `",`
	}
	return opts + `command="` + program + " phone --device " + id + `" ` + sshKeyText("ecdsa-sha2-nistp256", []byte("nistp256"), sshKey) + " devtools:" + name
}

func throwawayLine(program, pairing string, expires time.Time, public []byte) string {
	return `restrict,expiry-time="` + expires.Local().Format("20060102150405") + `",command="` + program + " phone enroll --pairing " + pairing + `" ` +
		sshKeyText("ssh-ed25519", public) + " devtools-pair:" + pairing
}

// sshKeyText is a public key as authorized_keys has it: its type, and the
// base64 of the type and the parts, each as four bytes of length and
// itself.
func sshKeyText(kind string, parts ...[]byte) string {
	var b []byte
	for _, p := range append([][]byte{[]byte(kind)}, parts...) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	return kind + " " + base64.StdEncoding.EncodeToString(b)
}

// plainProgram reports whether p can stand in a forced command: an
// absolute path of characters that neither sshd nor a shell reads.
func plainProgram(p string) bool {
	return filepath.IsAbs(p) && !strings.ContainsFunc(p, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("/._+@-", r))
	})
}

// plainFrom reports whether s can be the patterns of from=: addresses,
// networks and names, with wildcards, apart by commas.
func plainFrom(s string) bool {
	return len(s) <= 1024 && !strings.ContainsFunc(s, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune(".:/*?!,_-", r))
	})
}
