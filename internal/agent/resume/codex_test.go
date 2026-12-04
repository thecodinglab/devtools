package resume

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// Thread ids of Codex 0.172.0: UUIDv7.
const (
	thread1 = "01a24031-9cdd-7982-9ea9-3c9aabb34e08"
	thread2 = "01a24032-2c9d-7321-9e75-38c2f8073638"
	thread3 = "01a24033-0000-7000-8000-000000000003"
)

// fakeProc points procRoot at a new directory and returns a function that
// gives pid an open file: a symlink fd/<n> to target, as /proc shows it.
func fakeProc(t *testing.T) func(pid, n int, target string) {
	root := t.TempDir()
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	return func(pid, n int, target string) {
		t.Helper()
		dir := filepath.Join(root, strconv.Itoa(pid), "fd")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, strconv.Itoa(n))); err != nil {
			t.Fatal(err)
		}
	}
}

// rollout writes the rollout file of thread id under sessions/ of a Codex
// home, its first line a session_meta with the given source (raw JSON, ""
// for none), modified at mod. It returns the path.
func rollout(t *testing.T, home, id, source string, mod time.Time) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", "2026", "12", "04")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := ""
	if source != "" {
		src = `,"source":` + source
	}
	// The shape Codex 0.172.0 writes, shortened.
	meta := `{"timestamp":"2026-12-04T08:36:07.151Z","ordinal":0,"type":"session_meta","payload":{"session_id":"` + id +
		`","id":"` + id + `","cwd":"/tmp","originator":"codex-tui","cli_version":"0.172.0"` + src +
		`,"base_instructions":{"text":"You are Codex."}}}` + "\n" +
		`{"timestamp":"2026-12-04T08:36:08.000Z","ordinal":1,"type":"response_item","payload":{}}` + "\n"
	path := filepath.Join(dir, "rollout-2026-12-04T09-35-22-"+id+".jsonl")
	if err := os.WriteFile(path, []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexLookupFindsTheOpenRolloutFile(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	now := time.Now()
	open(100, 0, "/dev/pts/3")
	open(100, 7, filepath.Join(home, "state_5.sqlite"))
	open(100, 49, rollout(t, home, thread1, `"cli"`, now))
	got, ok := Codex{}.Lookup(Process{Pid: 100})
	if !ok || got != thread1 {
		t.Fatalf("Lookup = %q, %v; want %q", got, ok, thread1)
	}
}

func TestCodexLookupTakesTheUsersThreadWrittenLast(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	now := time.Now()
	// After /new and a message: both threads are open, the new one is
	// written to. A subagent wrote later still, and is not the pane's.
	open(200, 49, rollout(t, home, thread1, `"cli"`, now.Add(-time.Minute)))
	open(200, 66, rollout(t, home, thread2, `"cli"`, now.Add(-time.Second)))
	open(200, 70, rollout(t, home, thread3, `{"subagent":{"thread_spawn":{"parent_thread_id":"`+thread2+`","depth":1}}}`, now))
	if got, ok := (Codex{}).Lookup(Process{Pid: 200}); !ok || got != thread2 {
		t.Fatalf("Lookup = %q, %v; want %q", got, ok, thread2)
	}

	// The old thread resumed with /resume is written to again: it is the
	// pane's now, though its name is older.
	if err := os.Chtimes(filepath.Join(home, "sessions", "2026", "12", "04", "rollout-2026-12-04T09-35-22-"+thread1+".jsonl"), now.Add(time.Second), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, ok := (Codex{}).Lookup(Process{Pid: 200}); !ok || got != thread1 {
		t.Fatalf("after /resume Lookup = %q, %v; want %q", got, ok, thread1)
	}
}

func TestCodexLookupTakesAThreadWithoutSource(t *testing.T) {
	open := fakeProc(t)
	open(300, 3, rollout(t, t.TempDir(), thread1, "", time.Now()))
	if got, ok := (Codex{}).Lookup(Process{Pid: 300}); !ok || got != thread1 {
		t.Fatalf("Lookup = %q, %v", got, ok)
	}
}

func TestCodexLookupRefusesWhatItCannotTrust(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	now := time.Now()
	write := func(name, body string) string {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := map[string]struct {
		pid    int
		target string
	}{
		"no fd directory": {pid: 1},
		"pid zero":        {pid: 0},
		"negative pid":    {pid: -4},
		"only a subagent": {pid: 2, target: rollout(t, home, thread3, `{"subagent":{"other":"guardian"}}`, now)},
		"another id":      {pid: 3, target: write("rollout-2026-12-04T09-35-22-"+thread2+".jsonl", `{"type":"session_meta","payload":{"id":"`+thread1+`","source":"cli"}}`+"\n")},
		"not json":        {pid: 5, target: write("rollout-2026-12-04T09-35-23-"+thread1+".jsonl", `{"type":"session_meta","payl`)},
		"no session_meta": {pid: 6, target: write("rollout-2026-12-04T09-35-24-"+thread1+".jsonl", `{"type":"response_item","payload":{"id":"`+thread1+`"}}`+"\n")},
		"not a rollout":   {pid: 7, target: write("history.jsonl", `{"type":"session_meta","payload":{"id":"`+thread1+`"}}`+"\n")},
		"name not an id":  {pid: 8, target: write("rollout-2026-12-04T09-35-25-x; rm -rf ~.jsonl", `{}`)},
		"a directory":     {pid: 9, target: filepath.Join(home, "sessions")},
		"gone":            {pid: 10, target: filepath.Join(home, "rollout-2026-12-04T09-35-26-"+thread1+".jsonl")},
	}
	for name, c := range cases {
		if c.target != "" {
			open(c.pid, 3, c.target)
		}
		if got, ok := (Codex{}).Lookup(Process{Pid: c.pid}); ok {
			t.Errorf("%s: Lookup = %q, want nothing", name, got)
		}
	}
}

func TestCodexLookupReadsALongSessionMeta(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	long := make([]byte, 200<<10)
	for i := range long {
		long[i] = 'x'
	}
	p := filepath.Join(home, "rollout-2026-12-04T09-35-22-"+thread1+".jsonl")
	body := `{"type":"session_meta","payload":{"id":"` + thread1 + `","source":"cli","base_instructions":{"text":"` + string(long) + `"}}}` + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	open(400, 3, p)
	if got, ok := (Codex{}).Lookup(Process{Pid: 400}); !ok || got != thread1 {
		t.Fatalf("Lookup = %q, %v", got, ok)
	}
}

func TestRolloutID(t *testing.T) {
	for name, want := range map[string]string{
		"rollout-2026-12-04T09-35-22-" + thread1 + ".jsonl":                      thread1,
		"rollout-2025-05-26T11-43-05-019e63aa-9930-7c01-ad4b-a5b416e02680.jsonl": "019e63aa-9930-7c01-ad4b-a5b416e02680",
		"rollout-" + thread1 + ".jsonl":                                          "",
		"rollout-2026-12-04T09-35-22-" + thread1 + ".json":                       "",
		"rollout-2026-12-04T09-35-22" + thread1 + ".jsonl":                       "",
		"rollout-2026-12-04T09-35-22-" + thread1[1:] + ".jsonl":                  "",
		"history.jsonl": "",
	} {
		got, ok := rolloutID(name)
		if got != want || ok != (want != "") {
			t.Errorf("rolloutID(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
}

func TestCodexCommandResumesTheThread(t *testing.T) {
	if got := (Codex{}).Command(thread1); !slices.Equal(got, []string{"codex", "resume", thread1}) {
		t.Fatalf("Command = %q", got)
	}
	if !(Codex{}).Valid(thread1) || (Codex{}).Valid("latest") || (Codex{}).Valid("") {
		t.Fatal("Valid takes what is not a thread id")
	}
}

func TestCodexLookupTakesTheResumedThreadBeforeItsFirstMessage(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	args := []string{"/etc/profiles/per-user/u/bin/codex", "--no-daemon", "resume", thread1}
	// Seen with Codex 0.172.0: `codex resume <id>` opens the rollout file
	// with the next message only.
	open(500, 0, "/dev/pts/3")
	if got, ok := (Codex{}).Lookup(Process{Pid: 500, Args: args}); ok {
		t.Fatalf("Lookup = %q from the arguments", got)
	}
	if got, _, ok := Find(Codex{}, []Process{{Pid: 500, Args: args}}); !ok || got != thread1 {
		t.Fatalf("Find = %q, %v; want %q", got, ok, thread1)
	}
	// A thread it started since (/new and a message) is the pane's.
	open(500, 66, rollout(t, home, thread2, `"cli"`, time.Now()))
	if got, _, ok := Find(Codex{}, []Process{{Pid: 500, Args: args}}); !ok || got != thread2 {
		t.Fatalf("Find = %q, %v; want %q", got, ok, thread2)
	}
}

func TestResumedID(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "resume", thread1}, thread1},
		{[]string{"codex", "-c", "model=\"o3\"", "resume", "--all", thread1, "go on"}, thread1},
		{[]string{"codex", "resume", "--last"}, ""},
		{[]string{"codex", "resume", "my-session"}, ""},
		{[]string{"codex", thread1}, ""},
		{[]string{"resume", thread1}, ""},
		{nil, ""},
	} {
		got, ok := resumedID(c.args)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("resumedID(%q) = %q, %v; want %q", c.args, got, ok, c.want)
		}
	}
}

func TestFindTakesTheOpenFileOfTheChildBeforeTheArgumentsOfTheLauncher(t *testing.T) {
	open := fakeProc(t)
	home := t.TempDir()
	// The npm launcher (node) starts the native Codex with its arguments;
	// the native one switched to thread2 and wrote to it.
	launcher := Process{Pid: 600, Args: []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js", "resume", thread1}}
	native := Process{Pid: 601, Args: []string{"/usr/lib/node_modules/@openai/codex/vendor/codex", "resume", thread1}}
	open(600, 0, "/dev/pts/3")
	open(601, 66, rollout(t, home, thread2, `"cli"`, time.Now()))
	if id, pid, ok := Find(Codex{}, []Process{launcher, native}); !ok || id != thread2 || pid != 601 {
		t.Fatalf("Find = %q, %d, %v; want %q of 601", id, pid, ok, thread2)
	}
	// Before its first message only the arguments know the thread.
	native.Pid = 602
	open(602, 0, "/dev/pts/3")
	if id, pid, ok := Find(Codex{}, []Process{launcher, native}); !ok || id != thread1 || pid != 600 {
		t.Fatalf("Find = %q, %d, %v; want %q of 600", id, pid, ok, thread1)
	}
	if _, _, ok := Find(Claude{}, []Process{launcher}); ok {
		t.Fatal("Claude goes by the arguments")
	}
}
