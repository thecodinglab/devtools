package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"devtools/internal/platform"
)

func TestAWatchOfTheChildrenTellsOfEveryChangeAndOfNothingElse(t *testing.T) {
	d := testDir(t)
	parent, child, stranger := NewID(), NewID(), NewID()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := d.WatchChildren(ctx, parent)
	told := func(what string) {
		t.Helper()
		select {
		case <-w.C:
		case <-time.After(10 * time.Second):
			t.Fatalf("not told that %s", what)
		}
		time.Sleep(20 * time.Millisecond) // the rest of the same change
		select {
		case <-w.C:
		default:
		}
	}
	silent := func(what string) {
		t.Helper()
		select {
		case <-w.C:
			t.Fatalf("told of a change: %s", what)
		case <-time.After(100 * time.Millisecond):
		}
	}
	list := func(want ...string) []LiveChild {
		t.Helper()
		kids, err := w.List(context.Background())
		if err != nil || len(kids) != len(want) {
			t.Fatalf("List = %+v, %v; want %q", kids, err, want)
		}
		for i, id := range want {
			if kids[i].Record.ID != id {
				t.Fatalf("child %d is %s, want %s", i, kids[i].Record.ID, id)
			}
		}
		return kids
	}
	list()
	silent("nothing was written")

	host := exec.Command("sleep", "60")
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	defer func() {
		if !ended {
			host.Process.Kill()
			host.Wait()
		}
	}()
	pid := host.Process.Pid
	start, err := platform.StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := func(id, parent, status string) {
		t.Helper()
		if err := d.WriteRecord(&Record{ID: id, Parent: parent, Created: now, Updated: now, StatusLast: status}); err != nil {
			t.Fatal(err)
		}
	}
	record(child, parent, "working")
	told("a record was written")
	list()
	if err := d.WriteRunFile(pid, RunFile{ID: child, Key: Key(child), Gen: 1, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	told("a host started")
	first := list(child)
	silent("nothing was written since")

	// What was not written since is not read again.
	record(stranger, NewID(), "working")
	told("another record was written")
	if again := list(child); again[0].Record != first[0].Record {
		t.Error("a record that did not change was read again")
	}
	record(child, parent, "blocked")
	told("the child's status changed")
	if kids := list(child); kids[0].Record.StatusLast != "blocked" {
		t.Errorf("the child is %s, want blocked", kids[0].Record.StatusLast)
	}
	done, stop := context.WithCancel(ctx)
	stop()
	if _, err := w.List(done); !errors.Is(err, context.Canceled) {
		t.Errorf("a list with a done context gave %v", err)
	}
	list(child)

	// A host that is killed leaves its run file: the kernel says it ended.
	// Its parent has not reaped it yet.
	host.Process.Kill()
	told("the host was killed")
	list()
	silent("the ended host is not looked at again")
	host.Wait()
	ended = true

	cancel()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-w.C:
	default:
	}
	record(child, parent, "idle")
	silent("the watch had ended")
}

// A read that fails for want of descriptors is no reason to forget a child.
func TestAWatchOfTheChildrenReadsAgainWhatFailedForAMoment(t *testing.T) {
	d := testDir(t)
	parent, child := NewID(), NewID()
	pid := os.Getpid()
	start, err := platform.StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := d.WriteRecord(&Record{ID: child, Parent: parent, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRunFile(pid, RunFile{ID: child, Key: Key(child), Gen: 1, HostStart: start}); err != nil {
		t.Fatal(err)
	}
	saved := readRunFile
	defer func() { readRunFile = saved }()
	readRunFile = func(path string) (RunFile, error) {
		return RunFile{}, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := d.WatchChildren(ctx, parent)
	if kids, err := w.List(ctx); err != nil || len(kids) != 0 {
		t.Fatalf("List = %+v, %v", kids, err)
	}
	readRunFile = saved
	select {
	case <-w.C:
	case <-time.After(10 * time.Second):
		t.Fatal("nothing says that the file can be read now")
	}
	if kids, err := w.List(ctx); err != nil || len(kids) != 1 {
		t.Fatalf("List = %+v, %v; want the child", kids, err)
	}
}
