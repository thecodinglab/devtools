package resume

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/agent"
)

// aiID is a conversation id of devtools ai: a version 4 UUID in lower case.
const aiID = "6f1c2b9e-3d4a-4f5b-8c6d-7e8f9a0b1c2d"

// aiStateFor makes a state directory of devtools ai with its run
// directory, and returns it.
func aiStateFor(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ai")
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeRunFile(t *testing.T, dir string, pid int, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "run", strconv.Itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTheAiResumerReadsTheRunFileOfTheHostPid(t *testing.T) {
	dir := aiStateFor(t)
	// The shape internal/ai/store writes: every member always present.
	writeRunFile(t, dir, 4242, `{"id":"`+aiID+`","key":"abcdefghijkl","gen":3,"socket":"/tmp/devtools-501/ai/abcdefghijkl.3.sock","host_start":1796836712001234,"harness_pid":4243,"harness_start":1796836712345678,"harness_argv":["claude","-p"]}`+"\n")
	writeRunFile(t, dir, 5000, `{"id":"0d5d7a35-2a52-4a3b-9b56-3a1e47c1c0aa","key":"x","gen":1,"socket":"","host_start":9,"harness_pid":0,"harness_start":0,"harness_argv":[]}`)
	if got, ok := (AI{State: dir}).Lookup(Process{Pid: 4242, Start: 1796836712001234, Args: []string{"devtools", "ai"}}); !ok || got != aiID {
		t.Fatalf("Lookup of the host 4242 = %q, %v; want %q", got, ok, aiID)
	}
	// The harness's pid names no run file: only the host's does.
	if got, ok := (AI{State: dir}).Lookup(Process{Pid: 4243, Start: 1796836712345678}); ok {
		t.Fatalf("Lookup of the harness = %q, want nothing", got)
	}
	if _, ok := (AI{State: dir}).Lookup(Process{Pid: 0}); ok {
		t.Fatal("Lookup of pid 0 found something")
	}
	// Without a state directory nothing is found.
	if got, ok := (AI{}).Lookup(Process{Pid: 4242, Start: 1796836712001234}); ok {
		t.Fatalf("Lookup without a state directory = %q", got)
	}
	if got, ok := (AI{State: "relative/ai"}).Lookup(Process{Pid: 4242, Start: 1796836712001234}); ok {
		t.Fatalf("Lookup with a relative state directory = %q", got)
	}

	if r, ok := For(Kind(agent.AI)); !ok || r != (AI{}) {
		t.Fatalf("For(ai) = %v, %v", r, ok)
	}
	if got := (AI{}).Command(aiID); !slices.Equal(got, []string{"devtools", "ai", "resume", aiID}) {
		t.Fatalf("Command = %q", got)
	}
}

func TestTheAiResumerRefusesAnInvalidId(t *testing.T) {
	dir := aiStateFor(t)
	for i, id := range []string{
		"",
		"latest",
		"../../etc/passwd",
		strings.ToUpper(aiID),                  // devtools ai writes lower case only
		"6f1c2b9e-3d4a-1f5b-8c6d-7e8f9a0b1c2d", // version 1
		"6f1c2b9e-3d4a-4f5b-cc6d-7e8f9a0b1c2d", // another variant
		"6f1c2b9e3d4a-4f5b-8c6d-7e8f9a0b1c2d-",
		aiID + " ; rm -rf ~",
	} {
		if (AI{}).Valid(id) {
			t.Errorf("Valid(%q)", id)
		}
		pid := 6000 + i
		writeRunFile(t, dir, pid, `{"id":`+strconv.Quote(id)+`,"key":"k","gen":1,"socket":"","host_start":5,"harness_pid":0,"harness_start":0,"harness_argv":[]}`)
		if got, ok := (AI{State: dir}).Lookup(Process{Pid: pid, Start: 5}); ok {
			t.Errorf("Lookup of a run file with the id %q = %q", id, got)
		}
	}
	if !(AI{}).Valid(aiID) {
		t.Errorf("Valid(%q) is false", aiID)
	}
	// What is not a run file is not read as one.
	for pid, body := range map[int]string{7001: "", 7002: "not json", 7003: `{"key":"k","host_start":5}`, 7004: `["` + aiID + `"]`} {
		writeRunFile(t, dir, pid, body)
		if got, ok := (AI{State: dir}).Lookup(Process{Pid: pid, Start: 5}); ok {
			t.Errorf("Lookup of %q = %q", body, got)
		}
	}
}

func TestTheAiResumerReadsTheRunFileBounded(t *testing.T) {
	dir := aiStateFor(t)
	head := `{"id":"` + aiID + `","key":"k","gen":1,"socket":"","host_start":5,"harness_pid":1,"harness_argv":["`
	tail := `"]}`
	fits := head + strings.Repeat("a", maxRunFile-len(head)-len(tail)) + tail
	writeRunFile(t, dir, 8001, fits)
	if got, ok := (AI{State: dir}).Lookup(Process{Pid: 8001, Start: 5}); !ok || got != aiID {
		t.Fatalf("a run file of exactly %d bytes: Lookup = %q, %v", len(fits), got, ok)
	}
	long := head + strings.Repeat("a", maxRunFile) + tail
	writeRunFile(t, dir, 8002, long)
	if got, ok := (AI{State: dir}).Lookup(Process{Pid: 8002, Start: 5}); ok {
		t.Fatalf("a run file of %d bytes, past the bound of %d: Lookup = %q", len(long), maxRunFile, got)
	}
}

// A host that was killed leaves its run file behind. A process that gets
// its pid later (after a reboot the pids start over) is not that host:
// until it writes a run file of its own, it holds no conversation the
// leftover names.
func TestTheAiResumerTakesTheRunFileOnlyForTheHostThatWroteIt(t *testing.T) {
	dir := aiStateFor(t)
	const pid, start = 4242, int64(1796836712001234)
	writeRunFile(t, dir, pid, `{"id":"`+aiID+`","key":"k","gen":1,"socket":"","host_start":1796836712001234,"harness_pid":0,"harness_start":0,"harness_argv":[]}`)
	r := AI{State: dir}
	if got, ok := r.Lookup(Process{Pid: pid, Start: start}); !ok || got != aiID {
		t.Fatalf("Lookup of the host that wrote it = %q, %v", got, ok)
	}
	for _, s := range []int64{start + 1, start - 1, 0} {
		if got, ok := r.Lookup(Process{Pid: pid, Start: s}); ok {
			t.Errorf("Lookup of pid %d started at %d, the run file's host at %d = %q", pid, s, start, got)
		}
	}
	// A run file without the host's start time names no process.
	for i, body := range []string{
		`{"id":"` + aiID + `","key":"k","gen":1,"socket":"","harness_pid":0,"harness_start":0,"harness_argv":[]}`,
		`{"id":"` + aiID + `","key":"k","gen":1,"socket":"","host_start":0,"harness_pid":0,"harness_start":0,"harness_argv":[]}`,
	} {
		writeRunFile(t, dir, 4300+i, body)
		for _, s := range []int64{0, start} {
			if got, ok := r.Lookup(Process{Pid: 4300 + i, Start: s}); ok {
				t.Errorf("Lookup of %s started at %d = %q", body, s, got)
			}
		}
	}
}

// What is at the path of a run file and is not a regular file is not read:
// a FIFO, which an open for reading would wait on for a writer, and a link
// to one, are refused at once, and so is a directory.
func TestTheAiResumerRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := aiStateFor(t)
	run := filepath.Join(dir, "run")
	fifo := filepath.Join(run, "9001.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fifo, filepath.Join(run, "9002.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(run, "9003.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A link to a regular run file is read as that file.
	writeRunFile(t, dir, 9004, `{"id":"`+aiID+`","key":"k","gen":1,"socket":"","host_start":5,"harness_pid":0,"harness_start":0,"harness_argv":[]}`)
	if err := os.Symlink(filepath.Join(run, "9004.json"), filepath.Join(run, "9005.json")); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{9001, 9002, 9003} {
		done := make(chan bool, 1)
		go func() {
			_, ok := (AI{State: dir}).Lookup(Process{Pid: pid, Start: 5})
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Errorf("Lookup of pid %d found a conversation", pid)
			}
		case <-time.After(2 * time.Second):
			// Unblock the lookup, so the test ends.
			if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				f.Close()
			}
			t.Fatalf("Lookup of pid %d still waits after two seconds", pid)
		}
	}
	if got, ok := (AI{State: dir}).Lookup(Process{Pid: 9005, Start: 5}); !ok || got != aiID {
		t.Fatalf("Lookup through a link to a run file = %q, %v", got, ok)
	}
}

func TestTheAiResumerReadsTheViewFileOfAPid(t *testing.T) {
	state := aiStateFor(t)
	views := filepath.Join(state, "views")
	if err := os.MkdirAll(views, 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "0b9bd2a5-6d2f-4a8c-9e57-1c64b1b6f5a1"
	r := AI{State: state}
	host := Process{Pid: 41, Start: 1795000000}
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"its own":            {`{"id":"` + id + `","start":1795000000}`, id},
		"of another process": {`{"id":"` + id + `","start":1794000000}`, ""},
		"without a start":    {`{"id":"` + id + `"}`, ""},
		"no id":              {`{"id":"../../etc","start":1795000000}`, ""},
		"no JSON":            {`{"id":`, ""},
		"too long":           {`{"id":"` + id + `","start":1795000000}` + strings.Repeat(" ", maxViewFile), ""},
	} {
		if err := os.WriteFile(filepath.Join(views, "41.json"), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Viewed(r, []Process{{Pid: 40, Start: 1}, host}); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		if got, ok := r.Lookup(host); ok {
			t.Errorf("%s: a view is resumed as %q", name, got)
		}
	}
	if got := Viewed(Claude{}, []Process{host}); got != "" {
		t.Errorf("Claude Code views %q", got)
	}
}
