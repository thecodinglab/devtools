package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"devtools/internal/session"
)

// What devtools pair needs of ssh besides a bridge: a command of devtools
// on another machine (Run), and the key the sshd of this machine shows
// (ScanHostKey).

// ErrWord is a word Run does not pass on.
var ErrWord = errors.New("remote: a word that is not of letters, digits, '.' and '-'")

// Run runs `devtools <words...>` on machine over ssh, with the fixed
// options of a bridge and the shared connections of controlDir ("" shares
// nothing), and returns its exit status and at most the last 8 KiB of its
// standard error. ssh hands the words to a shell over there, so each must
// be of letters, digits, '.' and '-' alone, and machine an alias
// (session.ValidMachine). An exit status of 255 is ssh's own: the machine
// was not reached, and err says why in one line for the user.
func Run(ctx context.Context, prog, controlDir, machine string, words ...string) (code int, stderr string, err error) {
	if !session.ValidMachine(machine) {
		return 0, "", fmt.Errorf("remote: %q is no machine", machine)
	}
	for _, w := range words {
		if w == "" || strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-") != "" {
			return 0, "", ErrWord
		}
	}
	if prog == "" {
		prog = "ssh"
	}
	s := sharing{login: true}
	if path, ok := controlPath(controlDir); ok {
		s.path = path
	}
	cmd := exec.CommandContext(ctx, prog, sshArgv(s.options(), machine, append([]string{"devtools"}, words...)...)...)
	errs := &tail{max: keptStderr}
	cmd.Stderr = errs
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return 0, "", &Failure{Reason: Unreachable, Text: "no answer in time"}
	}
	var exit *exec.ExitError
	switch {
	case runErr == nil:
		return 0, string(errs.Bytes()), nil
	case !errors.As(runErr, &exit):
		return 0, "", runErr
	case exit.ExitCode() == 255 || exit.ExitCode() == 127:
		return exit.ExitCode(), string(errs.Bytes()), Classify(exit.ExitCode(), errs.Bytes(), "")
	}
	return exit.ExitCode(), string(errs.Bytes()), nil
}

// ErrNoSSHD is no answer of an sshd with an ed25519 key.
var ErrNoSSHD = errors.New("no sshd with an ed25519 key answers")

// ScanHostKey asks the sshd at host and port, which is this machine, for its
// ed25519 host key, the raw 32 bytes, with ssh-keyscan. It is what a login
// over the network will be shown, whatever file sshd reads it from.
func ScanHostKey(ctx context.Context, host string, port uint16) (key [32]byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh-keyscan", "-T", "5", "-t", "ed25519", "-p", strconv.Itoa(int(port)), "--", host)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return key, err // no ssh-keyscan
		}
		return key, ErrNoSSHD
	}
	for line := range strings.Lines(out.String()) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if f := strings.Fields(line); len(f) >= 3 {
			if key, ok := ParseHostKey(strings.Join(f[1:], " ")); ok {
				return key, nil
			}
		}
	}
	return key, ErrNoSSHD
}

// ParseHostKey reads the raw key of a line "ssh-ed25519 <base64> [comment]".
func ParseHostKey(line string) (key [32]byte, ok bool) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "ssh-ed25519" {
		return key, false
	}
	b, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil || len(b) != 4+len("ssh-ed25519")+4+32 ||
		binary.BigEndian.Uint32(b) != uint32(len("ssh-ed25519")) || string(b[4:15]) != "ssh-ed25519" || binary.BigEndian.Uint32(b[15:]) != 32 {
		return key, false
	}
	copy(key[:], b[19:])
	return key, true
}
