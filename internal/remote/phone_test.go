package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// shellSSH is a program that notes its arguments and ends as script says.
func shellSSH(t *testing.T, script string) (prog, args string) {
	t.Helper()
	dir := t.TempDir()
	prog, args = filepath.Join(dir, "ssh"), filepath.Join(dir, "args")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+args+"'\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return prog, args
}

func TestRunStartsDevtoolsOverSSHWithTheFixedOptions(t *testing.T) {
	prog, args := shellSSH(t, "exit 0")
	code, _, err := Run(context.Background(), prog, "", "desktop", "pair", "remove", "iphone")
	if code != 0 || err != nil {
		t.Fatalf("Run = %d, %v", code, err)
	}
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	fixed := SSHArgs("desktop")
	fixed = fixed[:len(fixed)-1] // without "bridge"
	want := strings.Join(append(fixed, "pair", "remove", "iphone"), "\n") + "\n"
	if string(got) != want {
		t.Errorf("ssh got\n%s\nwant\n%s", got, want)
	}
}

func TestRunTellsTheStatusOfTheCommandFromAMachineItDidNotReach(t *testing.T) {
	prog, _ := shellSSH(t, "echo 'No phone named x' >&2; exit 4")
	if code, stderr, err := Run(context.Background(), prog, "", "desktop", "pair", "remove", "x"); code != 4 || err != nil || !strings.Contains(stderr, "No phone") {
		t.Errorf("a status of the command: %d, %q, %v", code, stderr, err)
	}
	prog, _ = shellSSH(t, "echo 'ssh: connect to host desktop port 22: Operation timed out' >&2; exit 255")
	_, _, err := Run(context.Background(), prog, "", "desktop", "pair", "remove", "x")
	var f *Failure
	if !errors.As(err, &f) || f.Reason != Unreachable {
		t.Errorf("a machine that is off: %v", err)
	}
}

func TestRunHandsNoWordToTheShellOverThereThatItWouldRead(t *testing.T) {
	prog, args := shellSSH(t, "exit 0")
	for _, words := range [][]string{{"pair", "a b"}, {"pair", "x;id"}, {"$(id)"}, {""}, {"a\nb"}} {
		if _, _, err := Run(context.Background(), prog, "", "desktop", words...); !errors.Is(err, ErrWord) {
			t.Errorf("Run(%q) = %v, want ErrWord", words, err)
		}
	}
	if _, _, err := Run(context.Background(), prog, "", "-oProxyCommand=id", "pair"); err == nil {
		t.Error("an option was taken for a machine")
	}
	if _, err := os.Stat(args); err == nil {
		t.Error("ssh was started")
	}
}

func TestParseHostKeyTakesARawEd25519KeyOnly(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	blob := binary.BigEndian.AppendUint32(nil, 11)
	blob = append(blob, "ssh-ed25519"...)
	blob = binary.BigEndian.AppendUint32(blob, 32)
	blob = append(blob, pub...)
	line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob)
	for _, l := range []string{line, line + " root@machine\n"} {
		if key, ok := ParseHostKey(l); !ok || !bytes.Equal(key[:], pub) {
			t.Errorf("ParseHostKey(%q) = %x, %v", l, key, ok)
		}
	}
	for _, l := range []string{"", "ssh-rsa " + line[12:], "ssh-ed25519", "ssh-ed25519 AAAA", "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob[:50])} {
		if _, ok := ParseHostKey(l); ok {
			t.Errorf("ParseHostKey(%q) took it", l)
		}
	}
}

func TestScanHostKeySaysThatNoSSHDAnswers(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/run/current-system/sw/bin") // TestMain leaves none
	if _, err := exec.LookPath("ssh-keyscan"); err != nil {
		t.Skip("no ssh-keyscan here")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	if _, err := ScanHostKey(context.Background(), "127.0.0.1", port); !errors.Is(err, ErrNoSSHD) {
		t.Errorf("err = %v, want ErrNoSSHD", err)
	}
}
