package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Clipboard is the clipboard of the desktop this process runs on, read
// through the programs of the system: wl-paste or xclip on Linux, osascript
// on macOS. Types are MIME types on every system ("image/png",
// "text/plain;charset=utf-8", "text/uri-list" for copied files, whose Read
// is one file:// URL per line); X11 also lists its own target names, such
// as UTF8_STRING. The window reads it only when the user asks to paste the
// clipboard as files (internal/clipboard).
type Clipboard interface {
	// Types lists the formats the clipboard holds now, the best first
	// where the system orders them; none when it is empty.
	Types(ctx context.Context) ([]string, error)
	// Read returns the clipboard's content in one of its types; more than
	// max bytes is ErrClipboardTooLarge.
	Read(ctx context.Context, typ string, max int64) ([]byte, error)
}

// ErrClipboardTooLarge: the clipboard holds more than Read was let read.
var ErrClipboardTooLarge = errors.New("the clipboard holds too much")

// ErrNoClipboard: no clipboard can be read here: no desktop session, or
// none of the programs that read it.
var ErrNoClipboard = errors.New("no clipboard can be read here")

// SystemClipboard returns the clipboard of the desktop that env names
// (WAYLAND_DISPLAY, DISPLAY on Linux); the programs run with env.
func SystemClipboard(env []string) (Clipboard, error) { return systemClipboard(env) }

// getenv is the value of key in env, the last one when it is there twice.
func getenv(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// runLimited runs a program of the clipboard and returns its output, at
// most max bytes; more ends the program and is ErrClipboardTooLarge. A
// program that fails is an error with the first line of what it wrote on
// stderr.
func runLimited(ctx context.Context, env []string, max int64, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &limitWriter{w: &stderr, n: 4096}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, rerr := io.ReadAll(io.LimitReader(out, max+1))
	if int64(len(data)) > max {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, ErrClipboardTooLarge
	}
	if err := cmd.Wait(); err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			return nil, fmt.Errorf("%s: %s", name, line)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if rerr != nil {
		return nil, rerr
	}
	return data, nil
}

// limitWriter keeps the first n bytes written to it and drops the rest.
type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}
