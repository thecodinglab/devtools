package servertest_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/server"
	"devtools/internal/server/servertest"
	"devtools/internal/testkit"
	"devtools/internal/testkit/golden"
)

const (
	conv1 = "0b9bd2a5-6d2f-4a8c-9e57-1c64b1b6f5a1"
	conv2 = "1c9bd2a5-6d2f-4a8c-9e57-1c64b1b6f5a2"
)

// A phone that took the size of a session with Fit does not keep it across
// a live upgrade: its connection ends with the old image, and the new one
// has the size the window gave the session.
func TestALiveUpgradeGivesASizeThatWasLentBack(t *testing.T) {
	dir := testkit.ShortTempDir(t)
	socket := servertest.Start(t, dir, servertest.WithLiveUpgrade())
	win := prototest.Dial(t, socket, prototest.Interactive())
	v := win.View(proto.ViewSet{Dir: dir, Name: "work", Cols: 100, Rows: 30})
	h := prototest.Interactive()
	h.Colors, h.Remote = nil, true
	ph := prototest.Dial(t, socket, h)
	ph.View(proto.ViewSet{Session: v.Session, Pane: v.Panes[0], Passive: true})
	ph.View(proto.ViewSet{Session: v.Session, Cols: 50, Rows: 40})
	// A passive view changes nothing and has the pane's own size.
	size := func() [2]int {
		c := prototest.Dial(t, socket, h)
		defer c.Close()
		c.View(proto.ViewSet{Session: v.Session, Pane: v.Panes[0], Passive: true})
		x := c.WaitScreen(v.Panes[0], "a frame", func(x golden.Screen) bool { return x.Cols > 0 })
		return [2]int{x.Cols, x.Rows}
	}
	testkit.Eventually(t, 10*time.Second, "the phone's size", func() bool { return size() == [2]int{50, 40} })

	if _, r := upgradeNow(t, socket); !r.OK {
		t.Fatalf("server.upgrade: %s %s", r.Code, r.Text)
	}
	win.WaitClosed()
	testkit.Eventually(t, 10*time.Second, "the upgrade completed", func() bool { return servertest.Upgrades(socket) == 1 })
	testkit.Eventually(t, 10*time.Second, "the window's size", func() bool { return size() == [2]int{100, 30} })
}

// What was told stays told across a live upgrade, and a conversation that
// ai.open reserved a pane for is found in it.
func TestALiveUpgradeKeepsNoticesAndReservations(t *testing.T) {
	dir := testkit.ShortTempDir(t)
	shell := filepath.Join(testkit.ShortTempDir(t), "sh")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nexec /bin/cat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []string
	var state string
	socket := servertest.Start(t, dir, servertest.WithLiveUpgrade(), servertest.WithOptions(func(o *server.Options) {
		// ai.open needs the shell of the user, which would run devtools ai.
		// This one waits instead.
		o.Shell = nil
		o.Env = append(slices.Clone(o.Env), "SHELL="+shell)
		state = o.StateDir
		o.Push = func(_ context.Context, job proto.PushJob) (proto.PushResult, error) {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, job.Notice)
			return proto.PushResult{Sent: 1}, nil
		}
	}))
	phone := filepath.Join(state, proto.PhoneDirName)
	if err := os.MkdirAll(phone, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(proto.PushWanted{Notify: true})
	if err := os.WriteFile(filepath.Join(phone, proto.PushWantedName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	notice := func(id string) (known bool) {
		t.Helper()
		c := prototest.Dial(t, socket, prototest.Oneshot(""))
		defer c.Close()
		r := c.Request(proto.AIHostNotice{Conversation: conv1, Event: proto.NoticeQuestion, Notice: id, At: time.Now().UnixMilli(),
			Title: "t", Cwd: dir, Harness: proto.AIHarnessClaude, Again: true})
		var res proto.AIHostNoticeResult
		if !r.OK || r.Msg.Decode(&res) != nil {
			t.Fatalf("ai.notice: %+v", r)
		}
		return res.Known
	}
	open := func() (res proto.AIOpenResult) {
		t.Helper()
		c := prototest.Dial(t, socket, prototest.Oneshot(""))
		defer c.Close()
		if r := c.Request(proto.AIOpen{Conversation: conv2, Cwd: dir, Name: "work"}); !r.OK || r.Msg.Decode(&res) != nil {
			t.Fatalf("ai.open: %+v", r)
		}
		return res
	}
	pushed := func(want ...string) func() bool {
		return func() bool { mu.Lock(); defer mu.Unlock(); return slices.Equal(told, want) }
	}
	if notice("q-1") {
		t.Fatal("known before it was told")
	}
	testkit.Eventually(t, 10*time.Second, "the first push", pushed("q-1"))
	first := open()
	if !first.Started {
		t.Fatalf("ai.open %+v", first)
	}

	testkit.Eventually(t, 10*time.Second, "the server is not busy", func() bool { _, r := upgradeNow(t, socket); return r.OK })
	testkit.Eventually(t, 10*time.Second, "the upgrade completed", func() bool { return servertest.Upgrades(socket) == 1 })
	if !notice("q-1") {
		t.Fatal("the new image forgot what was told")
	}
	if notice("q-2") {
		t.Fatal("a new notice is known")
	}
	testkit.Eventually(t, 10*time.Second, "the second push", pushed("q-1", "q-2"))
	first.Started = false
	if again := open(); again != first {
		t.Fatalf("after the upgrade ai.open gave %+v, before %+v", again, first)
	}
}
