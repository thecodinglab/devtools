package phone

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// screen is what devtools pair prints.
type screen struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *screen) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// pairing is a devtools pair that runs.
type pairing struct {
	screen *screen
	answer chan bool // what the user says
	asked  chan struct{}
	cancel context.CancelFunc
	end    chan error
	code   phonewire.PairingCode
	keys   string // authorized_keys
}

// pairRig is a machine with a sshd, as far as devtools pair looks.
func pairRig(t *testing.T) *rig {
	r := newRig(t)
	scan, file := scanHostKey, hostKeyFile
	t.Cleanup(func() { scanHostKey, hostKeyFile = scan, file })
	hostKeyFile = filepath.Join(r.home, "none")
	scanHostKey = func(context.Context, string, uint16) ([32]byte, error) { return [32]byte{1, 2, 3}, nil }
	bin := filepath.Join(r.home, "bin")
	r.write(filepath.Join(bin, "devtools"), "#!/bin/sh\n[ \"$1 $2\" = 'pair list' ]\n")
	os.Chmod(filepath.Join(bin, "devtools"), 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin:/run/current-system/sw/bin")
	return r
}

func (r *rig) startPairing(name string) *pairing {
	r.t.Helper()
	ctx, cancel := context.WithCancel(r.t.Context())
	p := &pairing{screen: &screen{}, answer: make(chan bool), asked: make(chan struct{}, 1), cancel: cancel, end: make(chan error, 1), keys: filepath.Join(r.home, ".ssh", "authorized_keys")}
	term := &Terminal{Out: p.screen, Confirm: func(string) bool { p.asked <- struct{}{}; return <-p.answer }}
	go func() { p.end <- r.Pair(ctx, PairOptions{Name: name, Addresses: []string{"127.0.0.1"}}, term) }()
	r.t.Cleanup(cancel)
	text := regexp.MustCompile(`devtools-pair-1\.\S+`)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s := text.FindString(p.screen.String()); s != "" && strings.Contains(p.screen.String(), "Waiting") {
			code, err := phonewire.ParsePairingCode(s)
			if err != nil {
				r.t.Fatal(err)
			}
			p.code = code
			return p
		}
		select {
		case err := <-p.end:
			r.t.Fatalf("devtools pair ended: %v\n%s", err, p.screen)
		default:
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("no code:\n%s", p.screen)
		}
	}
}

// phoneApp is the app's side of the channel "enroll".
type phoneApp struct {
	t   *testing.T
	in  *io.PipeWriter
	out *bufReader
	k   *appKeys
	tr  phonewire.Transcript
}

func (r *rig) app(p *pairing, k *appKeys) (*phoneApp, string) {
	r.t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		r.Enroll(hex.EncodeToString(p.code.Pairing[:]), "enroll", inR, outW)
		outW.Close()
		inR.Close()
	}()
	a := &phoneApp{t: r.t, in: inW, out: &bufReader{outR}, k: k}
	r.t.Cleanup(func() { inW.Close(); outR.Close() })
	line, _ := a.out.line()
	return a, line
}

func (a *phoneApp) ask(id uint64, m proto.Typed) proto.Msg {
	a.t.Helper()
	proto.WriteMsg(a.in, proto.Request(id, m))
	r, _ := proto.ReadMsg(a.out.r)
	return r
}

// sendKeys sends the keys and builds the transcript from the answer.
func (a *phoneApp) sendKeys(p *pairing) proto.Msg {
	a.t.Helper()
	m := a.ask(1, phonewire.EnrollKeys{SSHKey: a.k.ssh(), PushKey: a.k.push.PublicKey().Bytes(), Name: "My iPhone", App: "0.1"})
	var c phonewire.EnrollChallenge
	if m.T != proto.TypeOK || m.Decode(&c) != nil {
		return m
	}
	a.tr = phonewire.Transcript{Pairing: p.code.Pairing, HostKey: p.code.HostKey, Name: "My iPhone"}
	copy(a.tr.Throwaway[:], ed25519.NewKeyFromSeed(p.code.Throwaway[:]).Public().(ed25519.PublicKey))
	copy(a.tr.SSHKey[:], a.k.ssh())
	copy(a.tr.PushKey[:], a.k.push.PublicKey().Bytes())
	copy(a.tr.SignKey[:], c.SignKey)
	copy(a.tr.Challenge[:], c.Challenge)
	return m
}

func (p *pairing) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-p.end:
		b, _ := os.ReadFile(p.keys)
		if strings.Contains(string(b), "--pairing") {
			t.Errorf("the line of the throwaway key stays:\n%s", b)
		}
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("devtools pair goes on:\n%s", p.screen)
		return nil
	}
}

func TestAPhoneIsPairedOnceBothShowTheSameWords(t *testing.T) {
	r := pairRig(t)
	r.write(filepath.Join(r.home, ".ssh", "authorized_keys"), "ssh-ed25519 AAAA me\n")
	p := r.startPairing("iphone")
	if b, _ := os.ReadFile(p.keys); !strings.Contains(string(b), `restrict,expiry-time="`) || !strings.Contains(string(b), "/bin/devtools phone enroll --pairing "+hex.EncodeToString(p.code.Pairing[:])+`" ssh-ed25519 `) {
		t.Errorf("authorized_keys is\n%s", b)
	}
	if left := time.Until(p.code.Expires); left < 4*time.Minute || left > 5*time.Minute || p.code.Port != 22 || p.code.HostKey != [32]byte{1, 2, 3} {
		t.Errorf("the code is %+v", p.code)
	}
	// A second devtools pair meanwhile.
	if err := r.Pair(t.Context(), PairOptions{Name: "ipad"}, &Terminal{Out: io.Discard, Confirm: func(string) bool { return true }}); err == nil || !strings.Contains(err.Error(), "Another devtools pair") {
		t.Errorf("a second pairing: %v", err)
	}
	// The app logs in, loses the address, and logs in again.
	gone, line := r.app(p, newAppKeys(t))
	if line != phonewire.ReadyLine {
		t.Fatalf("the channel began with %q", line)
	}
	gone.in.Close()

	k := newAppKeys(t)
	a, line := r.app(p, k)
	if line != phonewire.ReadyLine {
		t.Fatalf("the channel began with %q", line)
	}
	if m := a.sendKeys(p); m.T != proto.TypeOK {
		t.Fatalf("enroll.keys: %+v", m)
	}
	if m := a.ask(2, phonewire.EnrollProof{Signature: k.sign(a.tr.ProofInput())}); m.T != proto.TypeOK {
		t.Fatalf("enroll.proof: %+v", m)
	}
	<-p.asked
	words := a.tr.Words()
	if !strings.Contains(p.screen.String(), strings.Join(words[:], "   ")) {
		t.Errorf("the words %v are not in\n%s", words, p.screen)
	}
	if ds, _ := r.Dir.Devices(); len(ds) != 0 {
		t.Error("the device is there before the yes")
	}
	p.answer <- true
	m, err := proto.ReadMsg(a.out.r)
	var done phonewire.EnrollDone
	if err != nil || m.T != phonewire.TypeEnrollDone || m.Decode(&done) != nil || done.Name != "iphone" || !phonewire.ValidID(done.Device) {
		t.Errorf("the end is %+v %+v, %v", m, done, err)
	}
	if err := p.ended(t); err != nil {
		t.Fatal(err)
	}
	ds, err := r.Dir.Devices()
	if err != nil || len(ds) != 1 || ds[0].ID != done.Device || !bytes.Equal(ds[0].SSHKey, k.ssh()) {
		t.Fatalf("the devices are %+v, %v", ds, err)
	}
	b, _ := os.ReadFile(p.keys)
	want := "ssh-ed25519 AAAA me\n" + keyLine(filepath.Join(r.home, "bin", "devtools"), "", done.Device, "iphone", k.ssh()) + "\n"
	if string(b) != want {
		t.Errorf("authorized_keys is\n%s\nwant\n%s", b, want)
	}
	if _, line := r.app(p, k); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrExpired+" ") {
		t.Errorf("a login after the end: %q", line)
	}

	// The same phone again, by another name: the first entry goes.
	p = r.startPairing("phone2")
	a, _ = r.app(p, k)
	a.sendKeys(p)
	a.ask(2, phonewire.EnrollProof{Signature: k.sign(a.tr.ProofInput())})
	<-p.asked
	p.answer <- true
	if err := p.ended(t); err != nil {
		t.Fatal(err)
	}
	if ds, _ := r.Dir.Devices(); len(ds) != 1 || ds[0].Name != "phone2" {
		t.Errorf("the devices are %+v", ds)
	}
	if b, _ := os.ReadFile(p.keys); strings.Contains(string(b), done.Device) || strings.Count(string(b), "--device") != 1 {
		t.Errorf("authorized_keys is\n%s", b)
	}
	if line, _ := r.firstLine(done.Device, "bridge"); !strings.HasPrefix(line, phonewire.ErrorPrefix+phonewire.ErrRevoked) {
		t.Errorf("the first entry: %q", line)
	}
}

func TestWhatEndsAPairing(t *testing.T) {
	r := pairRig(t)
	// told is what the app reads at the end.
	told := func(a *phoneApp) (code string) {
		m, _ := proto.ReadMsg(a.out.r)
		if rep, ok := proto.AsReply(m); ok {
			return rep.Code
		}
		var x phonewire.EnrollRefused
		if m.T == phonewire.TypeEnrollRefused {
			m.Decode(&x)
		}
		return x.Code
	}
	ready := func(p *pairing) *phoneApp {
		k := newAppKeys(t)
		a, _ := r.app(p, k)
		a.sendKeys(p)
		if m := a.ask(2, phonewire.EnrollProof{Signature: k.sign(a.tr.ProofInput())}); m.T != proto.TypeOK {
			t.Fatalf("enroll.proof: %+v", m)
		}
		<-p.asked
		return a
	}
	for what, c := range map[string]struct {
		do   func(p *pairing) string // the code the app is told
		code string
		says string
	}{
		"a no":           {func(p *pairing) string { a := ready(p); p.answer <- false; return told(a) }, phonewire.CodeRefused, "Nothing was paired"},
		"the phone goes": {func(p *pairing) string { a := ready(p); a.in.Close(); return "" }, "", "went away"},
		"a second channel": {func(p *pairing) string {
			a := ready(p)
			go r.app(p, newAppKeys(t))
			return told(a)
		}, phonewire.CodeRefused, "second time"},
		"a signature of another key": {func(p *pairing) string {
			a, _ := r.app(p, newAppKeys(t))
			a.sendKeys(p)
			proto.WriteMsg(a.in, proto.Request(2, phonewire.EnrollProof{Signature: newAppKeys(t).sign(a.tr.ProofInput())}))
			return told(a)
		}, phonewire.ErrInvalid, "did not prove"},
		"a signature of another transcript": {func(p *pairing) string {
			a, _ := r.app(p, newAppKeys(t))
			a.sendKeys(p)
			a.tr.HostKey[0]++ // somebody in between showed another key
			proto.WriteMsg(a.in, proto.Request(2, phonewire.EnrollProof{Signature: a.k.sign(a.tr.ProofInput())}))
			return told(a)
		}, phonewire.ErrInvalid, "did not prove"},
		"a push key of low order": {func(p *pairing) string {
			a, _ := r.app(p, newAppKeys(t))
			proto.WriteMsg(a.in, proto.Request(1, phonewire.EnrollKeys{SSHKey: a.k.ssh(), PushKey: make([]byte, 32), Name: "x"}))
			return told(a)
		}, phonewire.ErrInvalid, "keys that are none"},
		"a point that is on no curve": {func(p *pairing) string {
			a, _ := r.app(p, newAppKeys(t))
			key := a.k.ssh()
			key[64] ^= 1
			proto.WriteMsg(a.in, proto.Request(1, phonewire.EnrollKeys{SSHKey: key, PushKey: a.k.push.PublicKey().Bytes(), Name: "x"}))
			return told(a)
		}, phonewire.ErrInvalid, "keys that are none"},
		"ctrl-c": {func(p *pairing) string { p.cancel(); return "" }, "", "canceled"},
	} {
		p := r.startPairing("iphone")
		if code := c.do(p); code != c.code {
			t.Errorf("%s: the app is told %q, want %q", what, code, c.code)
		}
		if err := p.ended(t); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", what, err, c.says)
		}
		if ds, _ := r.Dir.Devices(); len(ds) != 0 {
			t.Fatalf("%s: a device was paired", what)
		}
		if _, err := os.Stat(r.Dir.path(phonewire.PairSocket)); err == nil {
			t.Errorf("%s: the socket stays", what)
		}
	}
}

func TestACodeRunsOut(t *testing.T) {
	r := pairRig(t)
	defer func(d time.Duration) { pairTime = d }(pairTime)
	pairTime = 1500 * time.Millisecond
	p := r.startPairing("iphone")
	if err := p.ended(t); err == nil || !strings.Contains(err.Error(), "sshd reads "+p.keys) {
		t.Errorf("err = %v", err)
	}
}

func TestAPairingThatWasKilledLeavesNothingToTheNext(t *testing.T) {
	r := pairRig(t)
	keys := filepath.Join(r.home, ".ssh", "authorized_keys")
	r.write(keys, "one\n"+throwawayLine("/bin/devtools", randomID(), time.Now(), make([]byte, 32))+"\ntwo\n")
	r.write(r.Dir.path(phonewire.PairSocket), "")
	p := r.startPairing("iphone")
	p.cancel()
	p.ended(t)
	if b, _ := os.ReadFile(keys); string(b) != "one\ntwo\n" {
		t.Errorf("authorized_keys is %q", b)
	}
}

func TestAPairingThatCouldNotWorkIsRefusedAtOnce(t *testing.T) {
	r := pairRig(t)
	yes := func(string) bool { return true }
	old := filepath.Join(r.home, "old", "devtools")
	r.write(old, "#!/bin/sh\necho 'unknown command \"pair\"' >&2\nexit 1\n")
	os.Chmod(old, 0o755)
	otherKey := filepath.Join(r.home, "other.pub")
	r.write(otherKey, "ssh-ed25519 "+base64.StdEncoding.EncodeToString(append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), make([]byte, 32)...))+"\n")
	r.pair("taken")
	for what, c := range map[string]struct {
		o    PairOptions
		term *Terminal
		says string
	}{
		"no name":                 {PairOptions{}, &Terminal{Confirm: yes}, "small letters"},
		"a name with a blank":     {PairOptions{Name: "My iPhone"}, &Terminal{Confirm: yes}, "small letters"},
		"a name that is taken":    {PairOptions{Name: "taken"}, &Terminal{Confirm: yes}, "is paired already"},
		"no terminal":             {PairOptions{Name: "a"}, &Terminal{}, "needs a terminal"},
		"a program with a blank":  {PairOptions{Name: "a", Program: "/a b"}, &Terminal{Confirm: yes}, "cannot be the program"},
		"a program in the store":  {PairOptions{Name: "a", Program: "/nix/store/abc-devtools/bin/devtools"}, &Terminal{Confirm: yes}, "cannot be the program"},
		"an older program":        {PairOptions{Name: "a", Program: old}, &Terminal{Confirm: yes}, "without devtools pair"},
		"patterns with a quote":   {PairOptions{Name: "a", From: `x",command="id`}, &Terminal{Confirm: yes}, "--from takes"},
		"an address with a blank": {PairOptions{Name: "a", Addresses: []string{"a b"}}, &Terminal{Confirm: yes}, "is no address"},
		"another host key":        {PairOptions{Name: "a", KeyFile: otherKey}, &Terminal{Confirm: yes}, "another host key"},
		"a key file that is none": {PairOptions{Name: "a", KeyFile: old}, &Terminal{Confirm: yes}, "holds no public"},
	} {
		c.term.Out = io.Discard
		if err := r.Pair(t.Context(), c.o, c.term); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", what, err, c.says)
		}
	}
	scanHostKey = func(context.Context, string, uint16) ([32]byte, error) { return [32]byte{}, fmt.Errorf("refused") }
	if err := r.Pair(t.Context(), PairOptions{Name: "a"}, &Terminal{Out: io.Discard, Confirm: yes}); err == nil || !strings.Contains(err.Error(), "No sshd") {
		t.Errorf("without a sshd: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".ssh", "authorized_keys")); err == nil {
		t.Error("authorized_keys was written")
	}
}

func TestAPhoneIsPairedByHandWithoutTouchingAuthorizedKeys(t *testing.T) {
	r := pairRig(t)
	k := newAppKeys(t)
	code := phonewire.KeysCode{Name: "iPhone"}
	copy(code.SSHKey[:], k.ssh())
	copy(code.PushKey[:], k.push.PublicKey().Bytes())
	var out bytes.Buffer
	if err := r.Pair(t.Context(), PairOptions{Name: "iphone", Keys: code.String(), Addresses: []string{"box"}, Port: 2222}, &Terminal{Out: &out}); err != nil {
		t.Fatal(err)
	}
	ds, _ := r.Dir.Devices()
	if len(ds) != 1 {
		t.Fatal("no device")
	}
	if line := keyLine(filepath.Join(r.home, "bin", "devtools"), "", ds[0].ID, "iphone", k.ssh()); !strings.Contains(out.String(), "\n"+line+"\n") {
		t.Errorf("the line is not in\n%s", &out)
	}
	m, err := phonewire.ParseMachineCode(regexp.MustCompile(`devtools-machine-1\.\S+`).FindString(out.String()))
	if err != nil || hex.EncodeToString(m.Device[:]) != ds[0].ID || m.Port != 2222 || m.Addresses[0] != "box" {
		t.Errorf("the machine's code is %+v, %v", m, err)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".ssh")); err == nil {
		t.Error("~/.ssh was written")
	}
	if err := r.Pair(t.Context(), PairOptions{Name: "b", Keys: code.String()[:80]}, &Terminal{Out: &out}); err == nil || !strings.Contains(err.Error(), "not the whole text") {
		t.Errorf("a text cut short: %v", err)
	}
}

func TestAPhoneIsRemovedOnTheOtherMachinesUnderItsNameOrKey(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	var out bytes.Buffer
	var ran []string
	run := func(_ context.Context, machine string, words ...string) (int, string, error) {
		ran = append(ran, machine+" "+strings.Join(words, " "))
		switch machine {
		case "none":
			return ExitNotPaired, "No phone\n", nil
		case "old":
			return 1, "unknown command \"pair\" for \"devtools\"\n", nil
		case "off":
			return 255, "", fmt.Errorf("no route")
		case "broken":
			return 1, "first\nread-only file system\n", nil
		}
		return 0, "", nil
	}
	left, err := r.RemoveOn(t.Context(), run, []string{"good", "none", "old", "off", "broken"}, "iphone", []phonewire.Device{dev}, &Terminal{Out: &out})
	// An older devtools on the PATH there says nothing of the one the line
	// of the phone names.
	if strings.Join(left, " ") != "old off broken" || err != nil {
		t.Errorf("left are %q", left)
	}
	if ran[0] != "good pair remove --key-hash "+KeyHash(dev)+" iphone" {
		t.Errorf("it ran %q", ran[0])
	}
	for _, want := range []string{"good: removed", "none: was not paired", "old: its devtools is older", "off: not reached (no route)", "broken: not reached (read-only file system)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is not said in\n%s", want, &out)
		}
	}
	// Over there it has another name, and another phone has this one. The
	// name the user typed goes, and so does the phone; by the key alone, as
	// a repeat asks, the other phone stays.
	for name, want := range map[string]string{"iphone": "ipad", "": "ipad iphone"} {
		there := newRig(t)
		if _, err := there.Dir.add(phonewire.Device{ID: randomID(), Name: "my-phone", SSHKey: dev.SSHKey, PushKey: dev.PushKey}); err != nil {
			t.Fatal(err)
		}
		there.pair("ipad")
		there.pair("iphone")
		if _, err := there.Remove(name, KeyHash(dev), &Terminal{Out: io.Discard}); err != nil {
			t.Fatal(err)
		}
		if got := there.names(); got != want {
			t.Errorf("after the removal of %q and the key the devices are %s, want %s", name, got, want)
		}
	}
}

// names are the names of the paired devices.
func (r *rig) names() string {
	ds, err := r.Dir.Devices()
	if err != nil {
		r.t.Fatal(err)
	}
	var names []string
	for _, v := range ds {
		names = append(names, v.Name)
	}
	return strings.Join(names, " ")
}

// TestAMachineThatWasOffIsAskedByTheKeyUntilItConfirms: the phone is gone
// here once it was removed, so its key is remembered for the others, where
// it may have another name, and another phone this one.
func TestAMachineThatWasOffIsAskedByTheKeyUntilItConfirms(t *testing.T) {
	there := newRig(t)
	k := newAppKeys(t)
	lost := phonewire.Device{ID: randomID(), Name: "my-phone", SSHKey: k.ssh(), PushKey: k.push.PublicKey().Bytes()}
	if _, err := there.Dir.add(lost); err != nil {
		t.Fatal(err)
	}
	there.pair("iphone")
	r := newRig(t)
	dev := lost
	dev.ID, dev.Name = randomID(), "iphone"
	if _, err := r.Dir.add(dev); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var ran []string
	on := false
	during := func() {}
	run := func(_ context.Context, machine string, words ...string) (int, string, error) {
		ran = append(ran, machine+" "+strings.Join(words, " "))
		during()
		if machine != "off" {
			return 0, "", nil
		}
		if !on {
			return 255, "", errors.New("no route")
		}
		name := ""
		if words[2] == "--key-hash" && len(words) == 5 {
			name = words[4]
		} else if words[2] != "--key-hash" {
			name = words[2]
		}
		key := ""
		if words[2] == "--key-hash" {
			key = words[3]
		}
		if _, err := there.Remove(name, key, &Terminal{Out: io.Discard}); errors.Is(err, ErrNotPaired) {
			return ExitNotPaired, "", nil
		} else if err != nil {
			return 1, err.Error(), nil
		}
		return 0, "", nil
	}
	remove := func(name string) []string {
		t.Helper()
		ran = nil
		devs, err := r.Remove(name, "", &Terminal{Out: &out})
		if err != nil && err != ErrNotPaired {
			t.Fatal(err)
		}
		left, err := r.RemoveOn(t.Context(), run, []string{"desktop", "off"}, name, devs, &Terminal{Out: &out})
		if err != nil {
			t.Fatal(err)
		}
		return left
	}
	open := func() string {
		t.Helper()
		var b bytes.Buffer
		if err := r.ListOpen(&Terminal{Out: &b}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	// From before the first machine is asked, so that a removal that is cut
	// short forgets none.
	during = func() {
		if len(ran) == 1 && !strings.Contains(open(), "desktop, off") {
			t.Errorf("while the first machine is asked, open is %q", open())
		}
	}
	if left := remove("iphone"); !slices.Equal(left, []string{"off"}) {
		t.Fatalf("left are %q", left)
	}
	if s := open(); !strings.Contains(s, "may still use off.") || !strings.Contains(s, dev.ID) || strings.Contains(s, "desktop") {
		t.Errorf("pair list tells %q", s)
	}
	during = func() {}
	// Still off, and meanwhile another phone got the name here.
	r.pair("ipad")
	if left := remove("iphone"); !slices.Equal(left, []string{"off"}) || !slices.Equal(ran, []string{"off pair remove --key-hash " + KeyHash(dev)}) {
		t.Fatalf("left are %q, it ran %q", left, ran)
	}
	on = true
	if left := remove(dev.ID); len(left) != 0 || !slices.Equal(ran, []string{"off pair remove --key-hash " + KeyHash(dev)}) {
		t.Fatalf("left are %q, it ran %q", left, ran)
	}
	if there.names() != "iphone" || r.names() != "ipad" || open() != "" {
		t.Errorf("there are paired %q, here %q, open is %q", there.names(), r.names(), open())
	}
	// Once more: all of them, by the name and the key.
	if remove("iphone"); len(ran) != 2 || ran[0] != "desktop pair remove --key-hash "+KeyHash(dev)+" iphone" {
		t.Errorf("it ran %q", ran)
	}
	// One that is not known here has its name alone.
	if remove("other"); len(ran) != 2 || ran[0] != "desktop pair remove other" {
		t.Errorf("it ran %q", ran)
	}
}

// TestWhatIsRememberedOfRemovedPhonesKeepsNoneFromBeingRemoved: the file
// has a bound, and the revocation comes first.
func TestWhatIsRememberedOfRemovedPhonesKeepsNoneFromBeingRemoved(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	ds, err := r.Dir.devices()
	if err != nil {
		t.Fatal(err)
	}
	var machines []string
	for i := range 60 {
		machines = append(machines, strings.Repeat("m", 20)+strconv.Itoa(i))
	}
	for range 300 {
		ds.Revoked = append(ds.Revoked, phonewire.Revoked{ID: randomID(), Name: "old", KeyHash: strings.Repeat("a", 64), Machines: machines})
	}
	b, err := json.Marshal(ds)
	if err != nil || len(b) >= phonewire.MaxPhoneFile {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	r.write(r.Dir.path(phonewire.DevicesFile), string(b))
	if _, err := r.Remove("iphone", "", &Terminal{Out: io.Discard}); err != nil {
		t.Fatal(err)
	}
	ds, err = r.Dir.devices()
	if err != nil || len(ds.Devices) != 0 || len(ds.Revoked) < 100 || ds.Revoked[len(ds.Revoked)-1].ID != dev.ID {
		t.Errorf("%d devices and %d revoked ones, %v", len(ds.Devices), len(ds.Revoked), err)
	}
}

func TestOwnAddressesCanStandInACode(t *testing.T) {
	as := ownAddresses()
	if len(as) > phonewire.MaxAddresses {
		t.Errorf("%d addresses", len(as))
	}
	for _, a := range as {
		if !plainAddress(a) || strings.HasPrefix(a, "127.") || strings.HasPrefix(a, "fe80") {
			t.Errorf("%q is among them", a)
		}
	}
}
