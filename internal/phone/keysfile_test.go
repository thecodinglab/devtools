package phone

import (
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/phone/phonewire"
)

func TestAKeyLineIsAddedAndRemovedAndNothingElseChanges(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	other, _ := r.pair("ipad")
	path := filepath.Join(r.home, ".ssh", "authorized_keys")
	mine := keyLine("/p/bin/devtools", "100.64.0.0/10", dev.ID, dev.Name, dev.SSHKey)
	theirs := keyLine("/p/bin/devtools", "", other.ID, other.Name, other.SSHKey)
	for name, before := range map[string]string{
		"nothing": "", "a comment and a key": "# keys\n\nssh-ed25519 AAAA me\r\n", "no line break at the end": "ssh-ed25519 AAAA me",
		"a line that only mentions one": "#" + mine + "\nssh-ed25519 AAAA devtools-phone\n",
	} {
		r.write(path, before)
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		for _, l := range []string{mine, theirs} {
			if err := r.Dir.addKeyLine(path, l); err != nil {
				t.Fatal(err)
			}
		}
		full := before
		if full != "" && !strings.HasSuffix(full, "\n") {
			full += "\n"
		}
		if b, _ := os.ReadFile(path); string(b) != full+mine+"\n"+theirs+"\n" {
			t.Errorf("%s: added\n%s", name, b)
		}
		if n, err := r.Dir.removeKeyLines(path, deviceLine(dev.ID)); n != 1 || err != nil {
			t.Errorf("%s: removed %d, %v", name, n, err)
		}
		if b, _ := os.ReadFile(path); string(b) != full+theirs+"\n" {
			t.Errorf("%s: left\n%s", name, b)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: the mode is %v", name, fi.Mode())
		}
	}
	if left, _ := filepath.Glob(filepath.Join(r.home, ".ssh", ".*")); len(left) != 0 {
		t.Errorf("files stay: %q", left)
	}
}

func TestAFileThatIsNotThereIsMadeForItsOwnerAlone(t *testing.T) {
	r := newRig(t)
	path := filepath.Join(r.home, ".ssh", "authorized_keys")
	if n, err := r.Dir.removeKeyLines(path, pairingLine); n != 0 || err != nil {
		t.Errorf("removing from it: %d, %v", n, err)
	}
	if err := r.Dir.addKeyLine(path, "x"); err != nil {
		t.Fatal(err)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", p, fi.Mode(), err)
		}
	}
}

// TestAnEditOfSomebodyElseIsNotUndone: a key the user takes out, or puts in,
// while devtools writes its own edit.
func TestAnEditOfSomebodyElseIsNotUndone(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	path := filepath.Join(r.home, ".ssh", "authorized_keys")
	line := keyLine("/bin/devtools", "", dev.ID, dev.Name, dev.SSHKey)
	defer func() { keysWritten = func() {} }()
	for what, edit := range map[string]func() error{
		"adding":   func() error { return r.Dir.addKeyLine(path, "mine") },
		"removing": func() error { _, err := r.Dir.removeKeyLines(path, deviceLine(dev.ID)); return err },
	} {
		r.write(path, "one\nstolen\n"+line+"\n")
		times := 0
		keysWritten = func() {
			if times++; times == 1 {
				r.write(path, "one\n"+line+"\nnew\n")
			}
		}
		if err := edit(); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"adding": "one\n" + line + "\nnew\nmine\n", "removing": "one\nnew\n"}[what]
		if b, _ := os.ReadFile(path); string(b) != want || times != 2 {
			t.Errorf("%s: after %d attempts the file is\n%s", what, times, b)
		}
		if left, _ := filepath.Glob(filepath.Join(r.home, ".ssh", ".*")); len(left) != 0 {
			t.Errorf("%s: files stay: %q", what, left)
		}
	}
	// Two of devtools' own wait for each other.
	r.write(path, "one\n")
	keysWritten = func() { time.Sleep(20 * time.Millisecond) }
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() {
			if err := r.Dir.addKeyLine(path, "key-"+strconv.Itoa(i)); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if b, _ := os.ReadFile(path); strings.Count(string(b), "\nkey-") != 8 {
		t.Errorf("the file is\n%s", b)
	}
}

func TestASymlinkOnTheWayStays(t *testing.T) {
	r := newRig(t)
	real := filepath.Join(r.home, "dotfiles", "keys")
	r.write(real, "one\n")
	path := filepath.Join(r.home, ".ssh", "authorized_keys")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../dotfiles/keys", path); err != nil {
		t.Fatal(err)
	}
	if err := r.Dir.addKeyLine(path, "two"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(real); string(b) != "one\ntwo\n" {
		t.Errorf("the real file is %q", b)
	}
	if to, err := os.Readlink(path); err != nil || to != "../dotfiles/keys" {
		t.Errorf("the link is %q, %v", to, err)
	}
}

func TestAFileInTheNixStoreIsRefusedWithTheTwoWays(t *testing.T) {
	r := newRig(t)
	defer func(old string) { storeDir = old }(storeDir)
	storeDir = filepath.Join(r.home, "store")
	inIt := filepath.Join(storeDir, "abc-keys")
	r.write(inIt, "one\n")
	path := filepath.Join(r.home, ".ssh", "authorized_keys")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inIt, path); err != nil {
		t.Fatal(err)
	}
	second := r.Dir.path(phonewire.KeysFile)
	if _, err := r.Dir.keysFile(r.home); !errors.Is(err, errNix) || !strings.Contains(err.Error(), "AuthorizedKeysFile") || !strings.Contains(err.Error(), second) || !strings.Contains(err.Error(), "--key") {
		t.Errorf("err = %v", err)
	}
	if err := r.Dir.addKeyLine(path, "two"); !errors.Is(err, errNix) {
		t.Errorf("adding: %v", err)
	}
	if b, _ := os.ReadFile(inIt); string(b) != "one\n" {
		t.Errorf("the file in the store is %q", b)
	}
	// The user made the second file: the lines go there.
	r.write(second, "")
	if got, err := r.Dir.keysFile(r.home); got != second || err != nil {
		t.Errorf("with the second file: %q, %v", got, err)
	}
}

// TestSSHReadsTheLines has ssh-keygen read the two lines, options and all.
func TestSSHReadsTheLines(t *testing.T) {
	keygen := "/usr/bin/ssh-keygen" // the PATH of a development shell names none
	if _, err := os.Stat(keygen); err != nil {
		if keygen, err = exec.LookPath("ssh-keygen"); err != nil {
			t.Skip("no ssh-keygen here")
		}
	}
	r := newRig(t)
	dev, _ := r.pair("iphone")
	sign, err := r.Dir.signKey(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		keyLine("/p/bin/devtools", "100.64.0.0/10,*.example", dev.ID, dev.Name, dev.SSHKey),
		throwawayLine("/p/bin/devtools", randomID(), time.Now(), sign.Public().(ed25519.PublicKey)),
	} {
		path := filepath.Join(r.home, "line")
		r.write(path, line+"\n")
		out, err := exec.Command(keygen, "-l", "-f", path).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "SHA256:") {
			t.Errorf("%s\nssh-keygen says %s, %v", line, out, err)
		}
	}
}

func TestOnlyPlainPathsAndPatternsStandInALine(t *testing.T) {
	for p, want := range map[string]bool{
		"/etc/profiles/per-user/me/bin/devtools": true, "/home/me/.nix-profile/bin/devtools": true, "/opt/a@1_2+b/devtools": true,
		"devtools": false, `/a"b`: false, "/a b": false, "/a;b": false, "/a$b": false, "/a\nb": false, `/a\b`: false,
	} {
		if plainProgram(p) != want {
			t.Errorf("plainProgram(%q) = %v", p, !want)
		}
	}
	for p, want := range map[string]bool{
		"": true, "100.64.0.0/10,fd7a::/48,!10.0.0.1,*.example": true, `a"b`: false, "a b": false, "a\nb": false, strings.Repeat("a", 1025): false,
	} {
		if plainFrom(p) != want {
			t.Errorf("plainFrom(%q) = %v", p, !want)
		}
	}
}
