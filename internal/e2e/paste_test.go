package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// prefix ] in a window of the desktop that shows a session of the macmini:
// the image on the desktop's clipboard (a wl-paste of the test) lands in a
// file on the macmini, whose path is pasted into the macmini's pane.
func TestPasteFileSendsTheClipboardToThePaneOfAnotherMachine(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake clipboard is a wl-paste; macOS reads the pasteboard with osascript")
	}
	t.Parallel()
	a, b := StartMachine(t, "desktop"), StartMachine(t, "macmini")
	project(t, a, "alpha")
	project(t, b, "beta")
	Connect(t, a, b, "macmini", true)

	// the desktop's clipboard: a PNG larger than one chunk
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("0123456789abcdef"), 70000)...)
	clip := filepath.Join(a.Root(), "clipboard.png")
	if err := os.WriteFile(clip, png, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$*\" in\n--list-types) echo text/html; echo image/png ;;\n\"--no-newline --type image/png\") cat '" + clip + "' ;;\n*) exit 1 ;;\nesac\n"
	a.LinkTool("cat")
	if err := os.WriteFile(a.Bin("wl-paste"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	o := plain(a, 120, 24)
	o.Env = append(o.Env, "WAYLAND_DISPLAY=wayland-e2e")
	x := openSession(t, a, o, "alpha")
	eventually(t, 15*time.Second, "the link to the macmini is up", func() bool { return b.Welcome().Clients > 0 })
	visit(t, x, "macmini", "beta")

	x.Key("prefix+]")
	base := filepath.Join(b.StateDir, "paste")
	var path string
	eventually(t, 20*time.Second, "the image on the macmini", func() bool {
		ms, _ := filepath.Glob(filepath.Join(base, "*", "clipboard.png"))
		if len(ms) != 1 {
			return false
		}
		got, err := os.ReadFile(ms[0])
		if err != nil || !bytes.Equal(got, png) {
			return false
		}
		path = ms[0]
		return true
	})
	waitText(t, x, 15*time.Second, filepath.Base(filepath.Dir(path))+"/clipboard.png")
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the image: %v, mode %v", err, st.Mode())
	}
	if ms, _ := filepath.Glob(filepath.Join(a.StateDir, "paste", "*")); len(ms) != 0 {
		t.Fatalf("the desktop kept files of the paste: %v", ms)
	}
	if !strings.HasPrefix(path, b.Root()) {
		t.Fatalf("the image is at %s, outside the macmini", path)
	}
}
