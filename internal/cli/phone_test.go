package cli

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/phone"
	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/testkit"
)

// sshRig is a machine with a sshd of the test's, on 127.0.0.1, with its
// own config and keys: what a phone meets, but for the app.
type sshRig struct {
	t    *testing.T
	home string
	env  []string
	port int
	bin  string // devtools, a link to the test binary (TestMain)
}

// sshProgram finds a program of OpenSSH where a machine has it: the PATH of
// a development shell names none.
func sshProgram(t *testing.T, name string) string {
	t.Helper()
	for _, dir := range []string{"/usr/bin", "/usr/sbin", "/run/current-system/sw/bin"} {
		if path := filepath.Join(dir, name); isFile(path) {
			return path
		}
	}
	t.Skip("no " + name + " here")
	return ""
}

func isFile(path string) bool { fi, err := os.Stat(path); return err == nil && fi.Mode().IsRegular() }

func newSSHRig(t *testing.T) *sshRig {
	t.Helper()
	sshd := sshProgram(t, "sshd")
	home, err := filepath.EvalSymlinks(testkit.ShortTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	r := &sshRig{t: t, home: home, bin: filepath.Join(home, "bin", "devtools")}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"bin", ".ssh", "etc"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(self, r.bin); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, "config")
	if err := os.WriteFile(config, []byte("root "+home+"/dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := []string{"HOME=" + home, "XDG_STATE_HOME=" + home + "/s", "DEVTOOLS_CONFIG=" + config}
	r.env = append(testkit.CleanEnv(home, "PATH="+home+"/bin:/usr/bin:/bin:/run/current-system/sw/bin", "TERM=xterm-256color"), vars...)

	key := filepath.Join(home, "etc", "host")
	if out, err := exec.Command(sshProgram(t, "ssh-keygen"), "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.port = ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	conf := filepath.Join(home, "etc", "sshd_config")
	text := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
PidFile none
AuthorizedKeysFile %s
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
SetEnv %s
`, r.port, key, filepath.Join(home, ".ssh", "authorized_keys"), strings.Join(vars, " "))
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(home, "etc", "log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sshd, "-D", "-e", "-f", conf)
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		log.Close()
		if t.Failed() {
			b, _ := os.ReadFile(log.Name())
			t.Logf("sshd said\n%s", b)
		}
	})
	testkit.Eventually(t, 10*time.Second, "sshd listens", func() bool {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(r.port), time.Second)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	return r
}

// devtools runs a command of devtools on the machine.
func (r *sshRig) devtools(args ...string) (string, error) {
	cmd := exec.Command(r.bin, args...)
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ssh is a login with the key in the file key, which must meet the pinned
// host key.
func (r *sshRig) ssh(key string, hostKey []byte, args ...string) *exec.Cmd {
	known := filepath.Join(r.home, "etc", "known")
	line := fmt.Sprintf("[127.0.0.1]:%d %s\n", r.port, sshPublic("ssh-ed25519", hostKey))
	if err := os.WriteFile(known, []byte(line), 0o600); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command(sshProgram(r.t, "ssh"), append([]string{"-F", "none", "-T", "-i", key, "-p", strconv.Itoa(r.port),
		"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + known,
		"-o", "GlobalKnownHostsFile=none", "-o", "HostKeyAlgorithms=ssh-ed25519", "-o", "ConnectTimeout=10", "-o", "LogLevel=ERROR", "127.0.0.1"}, args...)...)
	cmd.Env = r.env
	return cmd
}

func sshPublic(kind string, parts ...[]byte) string {
	var b []byte
	for _, p := range append([][]byte{[]byte(kind)}, parts...) {
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(p))), p...)
	}
	return kind + " " + base64.StdEncoding.EncodeToString(b)
}

// throwawayFile writes the throwaway key of a code as ssh reads one
// (PROTOCOL.key of OpenSSH).
func (r *sshRig) throwawayFile(seed []byte) string {
	key := ed25519.NewKeyFromSeed(seed)
	pub := []byte(key.Public().(ed25519.PublicKey))
	str := func(ps ...[]byte) (b []byte) {
		for _, p := range ps {
			b = append(binary.BigEndian.AppendUint32(b, uint32(len(p))), p...)
		}
		return b
	}
	kind := []byte("ssh-ed25519")
	secret := append([]byte{0, 0, 0, 1, 0, 0, 0, 1}, str(kind, pub, key, nil)...)
	for i := byte(1); len(secret)%8 != 0; i++ {
		secret = append(secret, i)
	}
	b := append([]byte("openssh-key-v1\x00"), str([]byte("none"), []byte("none"), nil)...)
	b = binary.BigEndian.AppendUint32(b, 1)
	b = append(b, str(str(kind, pub), secret)...)
	path := filepath.Join(r.home, "etc", "throwaway")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: b}), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path
}

// login is a running ssh with its two ends.
type login struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out io.Reader
}

func (r *sshRig) open(cmd *exec.Cmd) *login {
	r.t.Helper()
	in, err := cmd.StdinPipe()
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		r.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return &login{cmd, in, out}
}

func (l *login) line() string {
	var b []byte
	var one [1]byte
	for {
		if _, err := io.ReadFull(l.out, one[:]); err != nil || one[0] == '\n' {
			return string(b)
		}
		b = append(b, one[0])
	}
}

// TestAPhoneOverSSH goes the whole way with the programs a machine runs: a
// real sshd, devtools pair in a terminal, the forced commands of both key
// lines, and the removal while a channel is open.
func TestAPhoneOverSSH(t *testing.T) {
	testkit.RequirePTY(t)
	r := newSSHRig(t)
	keys := filepath.Join(r.home, ".ssh", "authorized_keys")
	if err := os.WriteFile(keys, []byte("# mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pair := testkit.StartPTY(t, []string{r.bin, "pair", "iphone", "--address", "127.0.0.1", "--port", strconv.Itoa(r.port), "--sshd-key", filepath.Join(r.home, "etc", "host.pub")}, r.env, 200, 80)
	pair.WaitFor("Waiting for the phone", 20*time.Second)
	code, err := phonewire.ParsePairingCode(regexp.MustCompile(`devtools-pair-1\.\S+`).FindString(pair.Output()))
	if err != nil {
		t.Fatalf("%v in\n%s", err, pair.Output())
	}
	if !strings.Contains(pair.Output(), "▀") {
		t.Error("there is no picture of the code")
	}

	// The app: its keys, the exchange over the throwaway login, the words.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	push, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshKey, _ := key.PublicKey.Bytes()
	throwaway := r.throwawayFile(code.Throwaway[:])
	if out, _ := r.ssh(throwaway, code.HostKey[:], "call", "info").Output(); !strings.HasPrefix(string(out), phonewire.ErrorPrefix+phonewire.ErrUsage) {
		t.Errorf("the throwaway key was given %q", out)
	}
	l := r.open(r.ssh(throwaway, code.HostKey[:], "enroll"))
	if line := l.line(); line != phonewire.ReadyLine {
		t.Fatalf("enroll began with %q", line)
	}
	ask := func(id uint64, m proto.Typed, v any) {
		t.Helper()
		if err := proto.WriteMsg(l.in, proto.Request(id, m)); err != nil {
			t.Fatal(err)
		}
		a, err := proto.ReadMsg(l.out)
		if err != nil || a.T != proto.TypeOK || a.Decode(v) != nil {
			t.Fatalf("%s: %+v, %v", m.Type(), a, err)
		}
	}
	var challenge phonewire.EnrollChallenge
	ask(1, phonewire.EnrollKeys{SSHKey: sshKey, PushKey: push.PublicKey().Bytes(), Name: "My iPhone", App: "test"}, &challenge)
	tr := phonewire.Transcript{Pairing: code.Pairing, HostKey: code.HostKey, Name: "My iPhone"}
	copy(tr.Throwaway[:], ed25519.NewKeyFromSeed(code.Throwaway[:]).Public().(ed25519.PublicKey))
	copy(tr.SSHKey[:], sshKey)
	copy(tr.PushKey[:], push.PublicKey().Bytes())
	copy(tr.SignKey[:], challenge.SignKey)
	copy(tr.Challenge[:], challenge.Challenge)
	h := sha256.Sum256(tr.ProofInput())
	x, y, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		t.Fatal(err)
	}
	proof := make([]byte, 64)
	x.FillBytes(proof[:32])
	y.FillBytes(proof[32:])
	// A yes typed before the words are shown counts for nothing.
	pair.Write("y\n")
	time.Sleep(200 * time.Millisecond)
	ask(2, phonewire.EnrollProof{Signature: proof}, &struct{}{})
	words := tr.Words()
	pair.WaitFor(strings.Join(words[:], "   "), 10*time.Second)
	pair.WaitFor("[y/N]", 10*time.Second)
	time.Sleep(300 * time.Millisecond)
	if out, _ := r.devtools("pair", "list"); strings.Contains(out, "iphone") {
		t.Fatal("the phone was paired by a yes typed before the words")
	}
	pair.Write("y\n")
	m, err := proto.ReadMsg(l.out)
	var done phonewire.EnrollDone
	if err != nil || m.T != phonewire.TypeEnrollDone || m.Decode(&done) != nil {
		t.Fatalf("the end is %+v, %v\n%s", m, err, pair.Output())
	}
	if status, _ := pair.Wait(10 * time.Second); status != 0 {
		t.Errorf("devtools pair ended with %d\n%s", status, pair.Output())
	}
	b, _ := os.ReadFile(keys)
	if !strings.HasPrefix(string(b), "# mine\n") || strings.Contains(string(b), "--pairing") || strings.Count(string(b), "--device "+done.Device) != 1 {
		t.Errorf("authorized_keys is\n%s", b)
	}
	if out, err := r.devtools("pair", "list"); err != nil || !strings.HasPrefix(out, "iphone\tpaired ") || !strings.Contains(out, done.Device) {
		t.Errorf("devtools pair list: %q, %v", out, err)
	}

	// Its own key from now on.
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(r.home, "etc", "own")
	if err := os.WriteFile(own, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := r.ssh(throwaway, code.HostKey[:], "enroll").CombinedOutput(); err == nil || strings.Contains(string(out), "devtools-phone") {
		t.Errorf("the throwaway key still logs in: %q", out)
	}
	l = r.open(r.ssh(own, code.HostKey[:], "call", "info"))
	if line := l.line(); line != phonewire.ReadyLine {
		t.Fatalf("call info began with %q", line)
	}
	var info phonewire.InfoReply
	ask(1, phonewire.Info{}, &info)
	if info.Device.ID != done.Device || info.Device.Name != "iphone" || len(info.Methods) != len(phonewire.Methods) {
		t.Errorf("info = %+v", info)
	}
	if out, _ := r.ssh(own, code.HostKey[:], "bridge").Output(); !strings.HasPrefix(string(out), phonewire.ReadyLine+"\ndevtools-bridge-error no-server") {
		t.Errorf("bridge = %q", out)
	}
	for _, words := range [][]string{{"id"}, {"bridge;id"}, {"sh", "-c", "id"}, {}} {
		cmd := r.ssh(own, code.HostKey[:], words...)
		out, err := cmd.Output()
		if err == nil || !strings.HasPrefix(string(out), phonewire.ErrorPrefix+phonewire.ErrUsage) || strings.Contains(string(out), "uid=") {
			t.Errorf("%q = %q, %v", words, out, err)
		}
	}
	// restrict: nothing is forwarded.
	fwd := r.ssh(own, code.HostKey[:])
	fwd.Args = append(fwd.Args[:len(fwd.Args)-1], "-W", "127.0.0.1:"+strconv.Itoa(r.port), "127.0.0.1")
	if out, err := fwd.Output(); err == nil || len(out) != 0 {
		t.Errorf("a forwarding answered %q, %v", out, err)
	}

	// The phone is removed while a relay is open.
	ai := store.At(filepath.Join(r.home, "s", "devtools", "ai"))
	id := store.NewID()
	silentHost(t, ai, id)
	relay := r.open(r.ssh(own, code.HostKey[:], "relay", id))
	if line := relay.line(); line != phonewire.ReadyLine {
		t.Fatalf("relay began with %q", line)
	}
	out, err := r.devtools("pair", "remove", "iphone")
	if err != nil || !strings.Contains(out, "iphone is removed") || !strings.Contains(out, "1 open channel of it ended") {
		t.Errorf("devtools pair remove: %q, %v", out, err)
	}
	ended := make(chan struct{})
	go func() { io.Copy(io.Discard, relay.out); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the relay goes on after the removal")
	}
	if b, _ := os.ReadFile(keys); string(b) != "# mine\n" {
		t.Errorf("authorized_keys is\n%s", b)
	}
	if out, err := r.ssh(own, code.HostKey[:], "bridge").Output(); err == nil || len(out) != 0 {
		t.Errorf("the key still logs in: %q", out)
	}
	// Whoever puts the line back gains nothing.
	if err := os.WriteFile(keys, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := r.ssh(own, code.HostKey[:], "bridge").Output(); !strings.HasPrefix(string(out), phonewire.ErrorPrefix+phonewire.ErrRevoked) {
		t.Errorf("a line that came back gives %q", out)
	}
	cmd := exec.Command(r.bin, "pair", "remove", "iphone")
	cmd.Env = r.env
	cmd.Run()
	if cmd.ProcessState.ExitCode() != phone.ExitNotPaired {
		t.Errorf("a second removal ends with %d", cmd.ProcessState.ExitCode())
	}
}

// silentHost is a socket that takes connections for the conversation id,
// with the run file of this process.
func silentHost(t *testing.T, d store.Dir, id string) {
	t.Helper()
	if err := d.Make(); err != nil {
		t.Fatal(err)
	}
	path, err := d.Sockets().Path(store.Key(id), 1)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			if _, err := ln.Accept(); err != nil {
				return
			}
		}
	}()
	start, err := platform.StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRunFile(os.Getpid(), store.RunFile{ID: id, Key: store.Key(id), Gen: 1, Socket: path, HostStart: start}); err != nil {
		t.Fatal(err)
	}
}

func TestDevtoolsPhonePushPrintsOneResult(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", testkit.ShortTempDir(t))
	var out, errs bytes.Buffer
	t.Setenv(proto.PushJobEnv, "")
	if code := Run([]string{"phone", "push"}, &out, &errs); code != 2 || !strings.Contains(errs.String(), proto.PushJobEnv) {
		t.Errorf("without a job: %d, %q", code, errs.String())
	}
	job, _ := proto.PushJob{Kind: proto.PushNotice, Event: proto.NoticeFailed, Notice: "t-1"}.Encoded()
	t.Setenv(proto.PushJobEnv, job)
	var res proto.PushResult
	if code := Run([]string{"phone", "push"}, &out, &errs); code != 0 || json.Unmarshal(out.Bytes(), &res) != nil || res.Skipped != proto.PushSkipNoDevice || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("devtools phone push: %d, %q, %q", code, out.String(), errs.String())
	}
}

func TestDevtoolsPairListAndRemove(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", testkit.ShortTempDir(t))
	config := filepath.Join(t.TempDir(), "config")
	t.Setenv("DEVTOOLS_CONFIG", config)
	run := func(args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		return Run(args, &out, &errs), out.String(), errs.String()
	}
	if code, out, errs := run("pair", "list"); code != 0 || out != "" || !strings.HasPrefix(errs, "No phone is paired") {
		t.Errorf("an empty list: %d, %q, %q", code, out, errs)
	}
	if code, _, errs := run("pair"); code != 1 || !strings.HasPrefix(errs, "usage: devtools pair") {
		t.Errorf("without a name: %d, %q", code, errs)
	}
	if code, _, errs := run("pair", "iphone"); code != 1 || !strings.Contains(errs, "needs a terminal") {
		t.Errorf("without a terminal: %d, %q", code, errs)
	}
	var asked []string
	defer func(old phone.RunOn) { phoneRunOn = old }(phoneRunOn)
	phoneRunOn = func(_ context.Context, machine string, words ...string) (int, string, error) {
		asked = append(asked, machine+": "+strings.Join(words, " "))
		if machine == "off" {
			return 255, "", fmt.Errorf("no route")
		}
		return 0, "", nil
	}
	// Not paired here, and removed over there all the same.
	if err := os.WriteFile(config, []byte("machine desktop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := run("pair", "remove", "--machines", "iphone"); code != 0 || out != "desktop: removed.\n" || !strings.HasPrefix(errs, "No phone named iphone") || len(asked) != 1 || asked[0] != "desktop: pair remove iphone" {
		t.Errorf("%d, %q, %q, asked %q", code, out, errs, asked)
	}
	if err := os.WriteFile(config, []byte("machine desktop\nmachine off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run("pair", "remove", "--machines", "iphone"); code != 1 || !strings.Contains(errs, "Not removed on off.") || strings.Contains(errs, "pair list names") {
		t.Errorf("with a machine that is off: %d, %q", code, errs)
	}
	// A phone of this machine, with one machine off: it is asked by the key
	// until it answers, and the user is told so.
	dir, err := phone.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	dev := phonewire.Device{ID: strings.Repeat("ab", 16), Name: "iphone", SSHKey: append([]byte{4}, make([]byte, 64)...), PushKey: make([]byte, 32)}
	b, _ := json.Marshal(phonewire.Devices{Version: phonewire.DevicesVersion, Devices: []phonewire.Device{dev}})
	devices := filepath.Join(os.Getenv("XDG_STATE_HOME"), "devtools", proto.PhoneDirName, phonewire.DevicesFile)
	if err := os.MkdirAll(filepath.Dir(devices), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devices, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if ds, err := dir.Devices(); err != nil || len(ds) != 1 {
		t.Fatalf("%+v, %v", ds, err)
	}
	asked = nil
	hash := phone.KeyHash(dev)
	if code, out, errs := run("pair", "remove", "--machines", "iphone"); code != 1 || !strings.Contains(out, "iphone is removed") || !strings.Contains(errs, "Not removed on off.") || !strings.Contains(errs, "pair list names what is open") || strings.Join(asked, "|") != "desktop: pair remove --key-hash "+hash+" iphone|off: pair remove --key-hash "+hash+" iphone" {
		t.Errorf("%d, %q, %q, asked %q", code, out, errs, asked)
	}
	if code, out, errs := run("pair", "list"); code != 0 || out != "" || !strings.Contains(errs, "may still use off. devtools pair remove --machines "+dev.ID) {
		t.Errorf("the list: %d, %q, %q", code, out, errs)
	}
	asked = nil
	if code, _, errs := run("pair", "remove", "--machines", dev.ID); code != 1 || strings.Join(asked, "|") != "off: pair remove --key-hash "+hash {
		t.Errorf("again: %d, %q, asked %q", code, errs, asked)
	}
	// A devtools over there that knows no phones confirms nothing.
	answer := phoneRunOn
	phoneRunOn = func(context.Context, string, ...string) (int, string, error) {
		return 1, "unknown command \"pair\" for \"devtools\"\n", nil
	}
	if code, out, errs := run("pair", "remove", "--machines", dev.ID); code != 1 || !strings.Contains(out, "can still use it") || !strings.Contains(errs, "Not removed on off.") {
		t.Errorf("an older devtools: %d, %q, %q", code, out, errs)
	}
	phoneRunOn = answer
	// Given up on by hand, for that machine alone, and nobody is asked.
	asked = nil
	if code, _, errs := run("pair", "remove", "--forget", "desktop", "iphone"); code != phone.ExitNotPaired || !strings.Contains(errs, "is open on desktop") {
		t.Errorf("a machine that confirmed: %d, %q", code, errs)
	}
	if code, _, errs := run("pair", "remove", "--forget", "off", "--machines", "iphone"); code == 0 || !strings.Contains(errs, "forget") {
		t.Errorf("both flags: %d, %q", code, errs)
	}
	if code, out, errs := run("pair", "remove", "--forget", "off", "iphone"); code != 0 || errs != "" || !strings.Contains(out, "iphone can still use it") || asked != nil {
		t.Errorf("a machine given up on: %d, %q, %q, asked %q", code, out, errs, asked)
	}
	if code, out, errs := run("pair", "list"); code != 0 || out != "" || strings.Contains(errs, "off") {
		t.Errorf("the list after that: %d, %q, %q", code, out, errs)
	}
	// What the other machine runs then.
	if code, _, errs := run("pair", "remove", "--key-hash", hash); code != phone.ExitNotPaired || !strings.Contains(errs, "this key") {
		t.Errorf("by the key alone: %d, %q", code, errs)
	}
	if code, _, errs := run("pair", "remove"); code != 1 || !strings.HasPrefix(errs, "usage: devtools pair remove") {
		t.Errorf("without a name: %d, %q", code, errs)
	}
	if code, _, errs := run("pair", "remove", "--force x"); code == 0 || errs == "" {
		t.Errorf("a name that is an option: %d, %q", code, errs)
	}
}
