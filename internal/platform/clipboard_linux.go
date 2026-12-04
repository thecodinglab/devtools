package platform

import (
	"context"
	"os/exec"
	"strings"
)

// The clipboard of Linux: wl-paste (wl-clipboard) in a Wayland session,
// xclip in an X11 one. A Wayland session that has no wl-paste falls back
// to xclip through Xwayland.
func systemClipboard(env []string) (Clipboard, error) {
	if getenv(env, "WAYLAND_DISPLAY") != "" {
		if path, err := exec.LookPath("wl-paste"); err == nil {
			return wlClipboard{path: path, env: env}, nil
		}
	}
	if getenv(env, "DISPLAY") != "" {
		if path, err := exec.LookPath("xclip"); err == nil {
			return xClipboard{path: path, env: env}, nil
		}
	}
	return nil, ErrNoClipboard
}

// maxTypes bounds the list of types a clipboard program prints.
const maxTypes = 64 << 10

type wlClipboard struct {
	path string
	env  []string
}

func (c wlClipboard) Types(ctx context.Context) ([]string, error) {
	out, err := runLimited(ctx, c.env, maxTypes, c.path, "--list-types")
	if err != nil {
		if emptyClipboard(err) {
			return nil, nil
		}
		return nil, err
	}
	return lines(out), nil
}

func (c wlClipboard) Read(ctx context.Context, typ string, max int64) ([]byte, error) {
	return runLimited(ctx, c.env, max, c.path, "--no-newline", "--type", typ)
}

type xClipboard struct {
	path string
	env  []string
}

func (c xClipboard) Types(ctx context.Context) ([]string, error) {
	out, err := runLimited(ctx, c.env, maxTypes, c.path, "-selection", "clipboard", "-t", "TARGETS", "-o")
	if err != nil {
		if emptyClipboard(err) {
			return nil, nil
		}
		return nil, err
	}
	return lines(out), nil
}

func (c xClipboard) Read(ctx context.Context, typ string, max int64) ([]byte, error) {
	return runLimited(ctx, c.env, max, c.path, "-selection", "clipboard", "-t", typ, "-o")
}

// emptyClipboard reports whether a failed listing only says that nothing
// is copied: wl-paste's "Nothing is copied", xclip's "target TARGETS not
// available" when no program owns the clipboard.
func emptyClipboard(err error) bool {
	s := err.Error()
	return strings.Contains(s, "Nothing is copied") || strings.Contains(s, "not available") || strings.Contains(s, "No selection")
}

// lines are the lines of out that are not empty, without their ends.
func lines(out []byte) []string {
	var ls []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ls = append(ls, l)
		}
	}
	return ls
}
