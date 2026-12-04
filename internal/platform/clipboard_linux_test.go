package platform

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeClipboardTools puts a wl-paste and an xclip on PATH that answer from
// dir: types lists the types, one file per type holds its data (the type's
// slashes as "_"). Without a types file the clipboard is empty.
func fakeClipboardTools(t *testing.T) (dir string, env []string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
dir="` + dir + `"
log() { echo "$0 $*" >> "$dir/calls"; }
log "$@"
case "$*" in
--list-types|"-selection clipboard -t TARGETS -o")
	[ -f "$dir/types" ] || { echo "Nothing is copied" >&2; exit 1; }
	cat "$dir/types" ;;
"--no-newline --type "*) cat "$dir/$(echo "$3" | tr / _)" ;;
"-selection clipboard -t "*) cat "$dir/$(echo "$4" | tr / _)" ;;
*) echo "unexpected $*" >&2; exit 2 ;;
esac
`
	for _, name := range []string{"wl-paste", "xclip"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin:"+os.Getenv("PATH"))
	return dir, []string{"PATH=" + os.Getenv("PATH")}
}

func TestTheClipboardOfWaylandIsReadWithWlPaste(t *testing.T) {
	dir, env := fakeClipboardTools(t)
	c, err := SystemClipboard(append(env, "WAYLAND_DISPLAY=wayland-1", "DISPLAY=:0"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if types, err := c.Types(ctx); err != nil || types != nil {
		t.Fatalf("an empty clipboard has the types %q, %v", types, err)
	}
	png := []byte("\x89PNG\r\n\x1a\n\x00\x01binary\n")
	os.WriteFile(filepath.Join(dir, "types"), []byte("image/png\ntext/html\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "image_png"), png, 0o600)
	types, err := c.Types(ctx)
	if err != nil || !slices.Equal(types, []string{"image/png", "text/html"}) {
		t.Fatalf("Types = %q, %v", types, err)
	}
	got, err := c.Read(ctx, "image/png", 1<<20)
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("Read = %q, %v", got, err)
	}
	if _, err := c.Read(ctx, "image/png", int64(len(png)-1)); !errors.Is(err, ErrClipboardTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "xclip") {
		t.Fatalf("xclip ran in a Wayland session:\n%s", calls)
	}
}

func TestTheClipboardOfX11IsReadWithXclip(t *testing.T) {
	dir, env := fakeClipboardTools(t)
	c, err := SystemClipboard(append(env, "DISPLAY=:0"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "types"), []byte("TARGETS\nUTF8_STRING\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "UTF8_STRING"), []byte("some text"), 0o600)
	ctx := context.Background()
	if types, err := c.Types(ctx); err != nil || !slices.Equal(types, []string{"TARGETS", "UTF8_STRING"}) {
		t.Fatalf("Types = %q, %v", types, err)
	}
	if got, err := c.Read(ctx, "UTF8_STRING", 100); err != nil || string(got) != "some text" {
		t.Fatalf("Read = %q, %v", got, err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "wl-paste") {
		t.Fatalf("wl-paste ran in an X11 session:\n%s", calls)
	}
}

func TestNoDesktopHasNoClipboard(t *testing.T) {
	_, env := fakeClipboardTools(t)
	if _, err := SystemClipboard(env); !errors.Is(err, ErrNoClipboard) {
		t.Fatalf("SystemClipboard without a display: %v", err)
	}
}

func TestAFailingClipboardProgramSaysWhy(t *testing.T) {
	_, env := fakeClipboardTools(t)
	c, _ := SystemClipboard(append(env, "WAYLAND_DISPLAY=wayland-1"))
	_, err := c.Read(context.Background(), "weird/type", 100)
	if err == nil || !strings.Contains(err.Error(), "unexpected") && !strings.Contains(err.Error(), "No such file") {
		t.Fatalf("Read of a failing program: %v", err)
	}
}
