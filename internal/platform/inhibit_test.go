package platform

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The helper holds for as long as its standard input is open, and ends
// with Release, which reaps it.
func TestInhibitionEndsWithRelease(t *testing.T) {
	in, err := startInhibition([]string{"/bin/sh", "-c", "cat"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-in.Done():
		t.Fatalf("the helper ended before the release: %v", in.Err())
	case <-time.After(100 * time.Millisecond):
	}
	if in.Err() != nil {
		t.Fatalf("Err while it runs: %v", in.Err())
	}
	start := time.Now()
	in.Release()
	if d := time.Since(start); d >= releaseWait {
		t.Fatalf("Release took %v: the helper did not end with its input", d)
	}
	select {
	case <-in.Done():
	default:
		t.Fatal("Release returned before the helper ended")
	}
	in.Release() // idempotent
}

// A helper that cannot take the lock ends on its own, with what it said.
func TestInhibitionThatFailsSaysWhy(t *testing.T) {
	in, err := startInhibition([]string{"/bin/sh", "-c", "echo 'Failed to inhibit: Access denied' >&2; exit 1"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-in.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the failing helper did not end")
	}
	if err := in.Err(); err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("Err = %v, want what the helper said", err)
	}
	in.Release()
}

// A helper that ignores its input is killed after releaseWait.
func TestInhibitionKilledWhenItDoesNotEnd(t *testing.T) {
	in, err := startInhibition([]string{"/bin/sh", "-c", "exec sleep 60 </dev/null"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	in.Release()
	if d := time.Since(start); d > releaseWait+5*time.Second {
		t.Fatalf("Release took %v", d)
	}
}

func TestInhibitArgvLocksSleepOnly(t *testing.T) {
	argv, err := inhibitArgv("devtools", "a coding agent is working")
	if err == ErrNoInhibitor {
		t.Skip("no inhibitor on this machine")
	}
	if err != nil {
		t.Fatal(err)
	}
	switch runtime.GOOS {
	case "linux":
		for _, want := range []string{"--what=sleep", "--mode=block", "--who=devtools", "--why=a coding agent is working"} {
			if !slices.Contains(argv, want) {
				t.Errorf("argv %q lacks %s", argv, want)
			}
		}
	case "darwin":
		if !slices.Contains(argv, "-i") || slices.Contains(argv, "-d") {
			t.Errorf("argv %q: want -i and not -d", argv)
		}
	}
}

// A descendant of the helper that keeps its stderr open holds Release no
// longer than the kill.
func TestInhibitionReleaseDoesNotWaitForADescendant(t *testing.T) {
	in, err := startInhibition([]string{"/bin/sh", "-c", "sleep 60 </dev/null & exec cat"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	in.Release()
	if d := time.Since(start); d > 3*releaseWait {
		t.Fatalf("Release took %v", d)
	}
}
