package platform

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// A group read with too few descriptors left is an error, not a smaller
// group: with one, the directory of the threads opens and their children do
// not.
func TestProcGroupSaysThatItCouldNotRead(t *testing.T) {
	pid, pgid := os.Getpid(), syscall.Getpgrp()
	if procs, err := ProcGroup(pid, pgid); err != nil || len(procs) == 0 {
		t.Fatalf("the group of the test: %v, %v", procs, err)
	}
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	free := uint64(f.Fd()) // the lowest descriptor that is not taken
	f.Close()
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old); err != nil {
		t.Fatal(err)
	}
	defer syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old)
	for left := range uint64(2) {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: free + left, Max: old.Max}); err != nil {
			t.Fatal(err)
		}
		if procs, err := ProcGroup(pid, pgid); !errors.Is(err, syscall.EMFILE) {
			t.Errorf("with %d descriptors left: %d processes, %v; want EMFILE", left, len(procs), err)
		}
	}
}
