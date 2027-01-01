package phone

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// firstLine serves a command without input and returns its first line.
func (r *rig) firstLine(device, command string) (line string, code int) {
	var out bytes.Buffer
	code = r.Serve(device, command, strings.NewReader(""), &out)
	line, _, _ = strings.Cut(out.String(), "\n")
	return line, code
}

func TestALoginThatAsksForAnythingElseIsRefused(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	for _, command := range []string{"", "sh", "bridge x", "relay", "call", "enroll", "bridge;id", "relay ../x y", "call info; id", "bridge\nid", " bridge", "relay  x", "call Info", strings.Repeat("a", 300)} {
		line, code := r.firstLine(dev.ID, command)
		if !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrUsage+" ") || code != 1 {
			t.Errorf("%q: %q, status %d", command, line, code)
		}
	}
	if line, _ := r.firstLine(randomID(), "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrUnknownDevice+" ") {
		t.Errorf("a device that is not paired: %q", line)
	}
	if line, _ := r.firstLine("../../x", "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrUnknownDevice+" ") {
		t.Errorf("a device that is no id: %q", line)
	}
	log, err := os.ReadFile(r.Dir.path(phonewire.LogFile))
	if err != nil || !strings.Contains(string(log), dev.ID+" refused usage") {
		t.Errorf("the log says %q, %v", log, err)
	}
}

func TestAFileThatCannotBeReadRefusesTheLogin(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	for _, text := range []string{"{", `{"version":2,"devices":[]}`, `{"version":1,"devices":[{"id":"x"}]}`} {
		r.write(r.Dir.path(phonewire.DevicesFile), text)
		if line, _ := r.firstLine(dev.ID, "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrInternal+" ") {
			t.Errorf("%s: %q", text, line)
		}
	}
}

func TestABridgeWithoutAServerSaysSoAfterTheReadyLine(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	var out bytes.Buffer
	r.Serve(dev.ID, "bridge", strings.NewReader(""), &out)
	lines := strings.Split(out.String(), "\n")
	if lines[0] != phonewire.ReadyLine || !strings.HasPrefix(lines[1], "devtools-bridge-error no-server") {
		t.Errorf("the lines are %q", lines)
	}
}

func TestARelaySpeaksToTheHostOfItsConversationAlone(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	id := store.NewID()
	for command, code := range map[string]string{
		"relay abc": phonewire.ErrInvalid, "relay " + store.NewID(): phonewire.ErrNoHost,
	} {
		if line, _ := r.firstLine(dev.ID, command); !strings.HasPrefix(line, phonewire.ErrorPrefix+code+" ") {
			t.Errorf("%s: %q, want %s", command, line, code)
		}
	}
	// A host whose socket cannot be used, and one that names another file.
	r.run(id, "")
	if line, _ := r.firstLine(dev.ID, "relay "+id); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrNoEndpoint+" ") {
		t.Errorf("a host without an endpoint: %q", line)
	}
	r.run(id, filepath.Join(r.home, "elsewhere.sock"))
	if line, _ := r.firstLine(dev.ID, "relay "+id); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrNoEndpoint+" ") {
		t.Errorf("a run file that names another socket: %q", line)
	}

	r.host(id, nil, nil)
	c := r.channel(dev.ID, "relay "+id)
	if line, err := c.out.line(); line != phonewire.ReadyLine {
		t.Fatalf("the relay began with %q, %v", line, err)
	}
	if err := proto.WriteMsg(c.in, proto.Request(7, wire.Hello{Version: wire.Version, Role: wire.RoleView})); err != nil {
		t.Fatal(err)
	}
	m, err := proto.ReadMsg(c.out.r)
	var w struct{ Conversation string }
	if err != nil || m.ID != 7 || m.Decode(&w) != nil || w.Conversation != id {
		t.Errorf("the host answered %s for %q, %v", m.T, w.Conversation, err)
	}
	c.in.Close()
	if !c.ended(5 * time.Second) {
		t.Error("the relay goes on after its input ended")
	}
}

func TestARelayWhosePhoneSaysNothingEnds(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	id := store.NewID()
	r.host(id, nil, nil)
	r.silence = 200 * time.Millisecond
	in, _ := io.Pipe()
	var out bytes.Buffer
	began := time.Now()
	if code := r.Serve(dev.ID, "relay "+id, in, &out); code != 1 {
		t.Errorf("status %d", code)
	}
	if d := time.Since(began); d < 200*time.Millisecond || d > 5*time.Second {
		t.Errorf("it ended after %v", d)
	}
}

func TestOnlySoManyChannelsOfADeviceRunAtOnce(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	other, _ := r.pair("ipad")
	for range phonewire.MaxChannels {
		sleep := exec.Command("sleep", "60")
		if err := sleep.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sleep.Process.Kill(); sleep.Wait() })
		start, err := platform.StartTime(sleep.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Dir.writeJSON(filepath.Join(phonewire.ChannelsDir, strconv.Itoa(sleep.Process.Pid)+".json"),
			phonewire.Channel{Device: dev.ID, Start: start, Command: "bridge", Pid: sleep.Process.Pid}); err != nil {
			t.Fatal(err)
		}
	}
	if line, _ := r.firstLine(dev.ID, "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrBusy+" ") {
		t.Errorf("one more channel: %q", line)
	}
	if line, _ := r.firstLine(other.ID, "bridge"); line != phonewire.ReadyLine {
		t.Errorf("another device: %q", line)
	}
	// Files of processes that are gone count for nothing.
	r2, _ := os.ReadDir(r.Dir.path(phonewire.ChannelsDir))
	for _, f := range r2 {
		pid, _ := strconv.Atoi(strings.TrimSuffix(f.Name(), ".json"))
		if err := r.Dir.writeJSON(filepath.Join(phonewire.ChannelsDir, f.Name()), phonewire.Channel{Device: dev.ID, Start: 1, Pid: pid}); err != nil {
			t.Fatal(err)
		}
	}
	if line, _ := r.firstLine(dev.ID, "bridge"); line != phonewire.ReadyLine {
		t.Errorf("after the others ended: %q", line)
	}
	if left, _ := os.ReadDir(r.Dir.path(phonewire.ChannelsDir)); len(left) != 0 {
		t.Errorf("%d files of channels stay", len(left))
	}
}

func TestARemovedDeviceIsRefusedAndItsChannelsEnd(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	other, _ := r.pair("ipad")
	id := store.NewID()
	r.host(id, nil, nil)
	mine, theirs := r.channel(dev.ID, "relay "+id), r.channel(other.ID, "relay "+id)
	for _, c := range []*child{mine, theirs} {
		if line, err := c.out.line(); line != phonewire.ReadyLine {
			t.Fatalf("%q, %v", line, err)
		}
	}
	if err := r.Dir.changePush(dev.ID, func(p *phonewire.PushDevice) {
		p.Set = phonewire.PushSet{Revision: 1, Notifications: &phonewire.PushTarget{Token: "ab", Environment: "production", Topic: "x"}, Follow: []string{id}}
	}); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(r.home, ".ssh", "authorized_keys")
	r.write(keys, "# mine\nssh-ed25519 AAAA me\n"+keyLine("/bin/devtools", "", dev.ID, dev.Name, dev.SSHKey)+"\n"+keyLine("/bin/devtools", "", other.ID, other.Name, other.SSHKey)+"\n")

	var out bytes.Buffer
	if _, err := r.Remove("iphone", "", &Terminal{Out: &out}); err != nil {
		t.Fatal(err)
	}
	if !mine.ended(time.Second) {
		t.Error("the channel of the removed device goes on")
	}
	if theirs.ended(100 * time.Millisecond) {
		t.Error("the channel of another device ended")
	}
	if line, _ := r.firstLine(dev.ID, "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrRevoked+" ") {
		t.Errorf("a login after the removal: %q", line)
	}
	if b, _ := os.ReadFile(keys); string(b) != "# mine\nssh-ed25519 AAAA me\n"+keyLine("/bin/devtools", "", other.ID, other.Name, other.SSHKey)+"\n" {
		t.Errorf("authorized_keys is\n%s", b)
	}
	if b, _ := os.ReadFile(r.Dir.path(proto.PushWantedName)); strings.Contains(string(b), id) || strings.Contains(string(b), "true") {
		t.Errorf("wanted.json is still %s", b)
	}
	if _, err := r.Remove("iphone", "", &Terminal{Out: &out}); err != ErrNotPaired {
		t.Errorf("a second removal: %v", err)
	}
}

// sleeper is a process that runs until the test ends.
func sleeper(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

// TestARemovalEndsTheChannelsWhateverElseLiesThere: a file that cannot be
// read hides no other channel, and one a removal could not end is ended by
// the next, though the device is gone by then.
func TestARemovalEndsTheChannelsWhateverElseLiesThere(t *testing.T) {
	r := newRig(t)
	id := store.NewID()
	r.host(id, nil, nil)
	file := func(pid int) string { return r.Dir.channelPath(pid) }
	open := func(dev phonewire.Device) *child {
		t.Helper()
		c := r.channel(dev.ID, "relay "+id)
		if line, err := c.out.line(); line != phonewire.ReadyLine {
			t.Fatalf("%q, %v", line, err)
		}
		return c
	}
	dev, _ := r.pair("iphone")
	c := open(dev)
	stranger := sleeper(t)
	for _, text := range []string{"{", "{}", `{"device":"` + dev.ID + `","pid":1,"start":1}`} {
		r.write(file(stranger), text)
		gone := exec.Command("true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		r.write(file(gone.Process.Pid), text)
		_, err := r.Remove("iphone", "", &Terminal{Out: io.Discard})
		if err == nil || !strings.Contains(err.Error(), file(stranger)) || strings.Contains(err.Error(), file(gone.Process.Pid)) {
			t.Errorf("%s: the file that cannot be read is told as %v", text, err)
		}
		if !c.ended(time.Second) {
			t.Fatalf("%s: the channel goes on", text)
		}
		if _, err := os.Stat(file(stranger)); err != nil {
			t.Errorf("%s: the file of a process that runs: %v", text, err)
		}
		if _, err := os.Stat(file(gone.Process.Pid)); err == nil {
			t.Errorf("%s: the file of a process that has gone stays", text)
		}
		os.Remove(file(stranger))
		dev, _ = r.pair("iphone")
		c = open(dev)
	}

	// For now it cannot be told whether the channel runs: it is not lost.
	defer func(old func(int, int64) (bool, error)) { processRuns = old }(processRuns)
	processRuns = func(int, int64) (bool, error) { return false, errors.New("not now") }
	pid := strconv.Itoa(c.cmd.Process.Pid)
	if _, err := r.Remove("iphone", "", &Terminal{Out: io.Discard}); err == nil || !strings.Contains(err.Error(), pid) {
		t.Errorf("a channel that may go on is told as %v", err)
	}
	if ds, _ := r.Dir.Devices(); len(ds) != 0 {
		t.Errorf("the devices are %+v", ds)
	}
	if _, err := r.Remove("iphone", "", &Terminal{Out: io.Discard}); err == nil || errors.Is(err, ErrNotPaired) {
		t.Errorf("a second removal meanwhile: %v", err)
	}
	if c.ended(0) {
		t.Fatal("a process was ended that might have been another's")
	}
	processRuns = platform.Running
	var out bytes.Buffer
	if _, err := r.Remove("iphone", "", &Terminal{Out: &out}); err != ErrNotPaired || !strings.Contains(out.String(), "1 open channel") {
		t.Errorf("a later removal: %v, %q", err, &out)
	}
	if !c.ended(time.Second) {
		t.Error("the channel goes on after the second removal")
	}
	if left, _ := os.ReadDir(r.Dir.path(phonewire.ChannelsDir)); len(left) != 0 {
		t.Errorf("%d files of channels stay", len(left))
	}
}

// TestNoChannelOutlivesTheRemovalThatOvertakesIt starts channels while the
// device is removed: each either was refused or ended.
func TestNoChannelOutlivesTheRemovalThatOvertakesIt(t *testing.T) {
	r := newRig(t)
	id := store.NewID()
	r.host(id, nil, nil)
	for round := range 5 {
		dev, _ := r.pair("iphone")
		var all sync.WaitGroup
		cs := make([]*child, 8)
		for i := range cs {
			cs[i] = r.channel(dev.ID, "relay "+id)
			all.Go(func() {
				line, _ := cs[i].out.line()
				if line != phonewire.ReadyLine && line != "" && !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrRevoked) {
					t.Errorf("round %d: %q", round, line)
				}
			})
		}
		time.Sleep(time.Duration(rand.IntN(60)) * time.Millisecond)
		if _, err := r.Remove("iphone", "", &Terminal{Out: io.Discard}); err != nil {
			t.Fatal(err)
		}
		all.Wait()
		for i, c := range cs {
			if !c.ended(3 * time.Second) {
				t.Errorf("round %d: channel %d outlived the removal", round, i)
			}
		}
	}
}

func TestThePATHOfALoginGainsTheDirectoriesOfThePrograms(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "profile", "bin")
	local := filepath.Join(home, ".local", "bin")
	for _, d := range []string{bin, local} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := filepath.SplitList(AddPath("/usr/bin:/bin", filepath.Join(bin, "devtools"), home))
	if len(got) < 4 || got[0] != "/usr/bin" || got[1] != "/bin" || got[2] != bin || got[3] != local {
		t.Errorf("the PATH is %q", got)
	}
}

func TestTheLogKeepsItsBound(t *testing.T) {
	r := newRig(t)
	line := strings.Repeat("x", 1000)
	r.write(r.Dir.path(phonewire.LogFile), strings.Repeat(line+"\n", phonewire.MaxPhoneFile/1001))
	for range 20 {
		r.Dir.Log("a\nb", "bridge")
	}
	b, err := os.ReadFile(r.Dir.path(phonewire.LogFile))
	if err != nil || len(b) > phonewire.MaxPhoneFile*2/3 {
		t.Errorf("the log has %d bytes, %v", len(b), err)
	}
	if !strings.HasPrefix(string(b), line+"\n") || !strings.HasSuffix(string(b), " a b bridge\n") {
		t.Errorf("the log begins with %q and ends with %q", b[:20], b[len(b)-40:])
	}
}
