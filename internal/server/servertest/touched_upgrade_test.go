package servertest_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/server"
	"devtools/internal/server/servertest"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
)

// Somebody typed into the pane of a conversation, the server upgraded
// itself, and only then saw that the conversation had not started. The
// shell is theirs all the same.
func TestAShellSomebodyTypedIntoIsTheirsAfterALiveUpgrade(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip(err)
	}
	dir, bin := testkit.ShortTempDir(t), testkit.ShortTempDir(t)
	on := filepath.Join(bin, "go-on")
	for path, text := range map[string]string{
		filepath.Join(dir, ".bash_profile"): "PATH=" + bin + ":/usr/bin:/bin\n",
		filepath.Join(bin, "devtools"):      "#!/bin/sh\necho waiting\nwhile [ ! -e " + on + " ]; do sleep 0.05; done\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socket := servertest.Start(t, dir, servertest.WithLiveUpgrade(), servertest.WithOptions(func(o *server.Options) {
		o.Shell = nil
		o.Env = append(slices.Clone(o.Env), "SHELL="+bash)
		o.ProcInterval = 50 * time.Millisecond
	}))
	open := func() (res proto.AIOpenResult) {
		t.Helper()
		c := prototest.Dial(t, socket, prototest.Oneshot(""))
		defer c.Close()
		if r := c.Request(proto.AIOpen{Conversation: conv2, Cwd: dir, Name: "work"}); !r.OK || r.Msg.Decode(&res) != nil {
			t.Fatalf("ai.open: %+v", r)
		}
		return res
	}
	shows := func(win *prototest.Client, pane, text string) {
		t.Helper()
		win.WaitScreen(pane, text, func(x golden.Screen) bool { return strings.Contains(strings.Join(x.Lines, "\n"), text) })
	}
	first := open()
	win := prototest.Dial(t, socket, prototest.Interactive())
	win.View(proto.ViewSet{Session: first.Session, Cols: 80, Rows: 24})
	shows(win, first.Pane, "waiting")
	win.Key(first.Pane, "m", 0, "mine")
	shows(win, first.Pane, "mine")

	testkit.Eventually(t, 10*time.Second, "the server is not busy", func() bool { _, r := upgradeNow(t, socket); return r.OK })
	testkit.Eventually(t, 10*time.Second, "the upgrade completed", func() bool { return servertest.Upgrades(socket) == 1 })
	if again := open(); again.Started || again.Pane != first.Pane {
		t.Fatalf("while it starts ai.open gave %+v, before %+v", again, first)
	}
	if err := os.WriteFile(on, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var next proto.AIOpenResult
	testkit.Eventually(t, 10*time.Second, "the conversation is started again", func() bool { next = open(); return next.Started })
	if next.Pane == first.Pane {
		t.Fatal("ai.open replaced the shell somebody typed into")
	}
}
