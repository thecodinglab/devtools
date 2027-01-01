package phone

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/remote"
	"devtools/internal/ui"
)

// PairOptions are the flags of devtools pair.
type PairOptions struct {
	Name      string
	Program   string   // the devtools the key line names, "" for the one on PATH
	KeyFile   string   // the public host key of sshd, "" for /etc/ssh/ssh_host_ed25519_key.pub
	Addresses []string // in the order to try them, nil for those of the interfaces
	Port      uint16   // of sshd, 0 for 22
	From      string   // the patterns of from=
	Keys      string   // the text of the app, for a pairing by hand
}

// Terminal is where devtools pair talks with the user.
type Terminal struct {
	Out io.Writer
	// Confirm asks the question and reads the answer, true for a yes. It
	// drops what was typed before the question. nil: there is no terminal.
	Confirm func(question string) bool
	// Width and Height are those of the terminal, 0 when not known.
	Width, Height int
}

func (t *Terminal) say(kind string, args ...string) { fmt.Fprintln(t.Out, ui.Phone(kind, args...)) }

// said is an error in the words of ui.Phone.
func said(kind string, args ...string) error { return errors.New(ui.Phone(kind, args...)) }

// machine is what a code says of this machine.
type machine struct {
	program   string
	hostKey   [phonewire.KeyLen]byte
	port      uint16
	user      string
	name      string
	addresses []string
	home      string
}

// The seams of the tests.
var (
	scanHostKey = remote.ScanHostKey
	hostKeyFile = "/etc/ssh/ssh_host_ed25519_key.pub"
)

// describe finds out what the phone has to know of this machine, and
// refuses a pairing that could not work: without a sshd, with a host key
// that is not the one sshd shows, or with a program that is not there.
func (o *Options) describe(ctx context.Context, p PairOptions) (m machine, err error) {
	if m.home, err = os.UserHomeDir(); err != nil {
		return m, err
	}
	if !plainFrom(p.From) {
		return m, said("bad-from")
	}
	if m.program, err = o.program(ctx, p.Program); err != nil {
		return m, err
	}
	u, err := user.Current()
	if err != nil {
		return m, err
	}
	m.user, m.name, m.port = u.Username, machineName(), p.Port
	if m.user == "" || len(m.user) > phonewire.MaxUser {
		return m, fmt.Errorf("the name of the user %q is not between 1 and %d bytes", m.user, phonewire.MaxUser)
	}
	if m.port == 0 {
		m.port = 22
	}
	port := strconv.Itoa(int(m.port))
	if m.hostKey, err = scanHostKey(ctx, "127.0.0.1", m.port); err != nil {
		return m, said("no-sshd", port, err.Error())
	}
	path := p.KeyFile
	if path == "" {
		path = hostKeyFile
	}
	b, ok, err := readBounded(path, maxKeyFile)
	if p.KeyFile != "" && (err != nil || !ok) {
		return m, said("bad-key-file", path)
	}
	// Without the usual file, what this machine's own sshd shows over the
	// loopback is the key.
	if err == nil && ok {
		key, ok := remote.ParseHostKey(string(b))
		if !ok {
			return m, said("bad-key-file", path)
		}
		if key != m.hostKey {
			return m, said("other-key", path, port)
		}
	}
	if m.addresses = p.Addresses; len(m.addresses) == 0 {
		m.addresses = ownAddresses()
	}
	for _, a := range m.addresses {
		if !plainAddress(a) {
			return m, said("bad-address", a)
		}
	}
	if len(m.addresses) == 0 {
		return m, said("no-address")
	}
	m.addresses = m.addresses[:min(len(m.addresses), phonewire.MaxAddresses)]
	return m, nil
}

// program is the devtools a login starts: that of PATH, whose link in the
// profile stays when the build behind it changes. A path in the Nix store
// would end with the next garbage collection.
func (o *Options) program(ctx context.Context, named string) (string, error) {
	if named != "" {
		if real := filepath.Clean(named); !plainProgram(real) || inStore(real) {
			return "", said("bad-program", named)
		}
		return filepath.Clean(named), o.runs(ctx, filepath.Clean(named))
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, "devtools")
		if !plainProgram(path) || inStore(path) {
			continue
		}
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return path, o.runs(ctx, path)
		}
	}
	return "", said("no-program")
}

// runs asks the program for its paired phones, which an older build does
// not know: such a one would leave every login without an answer.
func (o *Options) runs(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := platform.RunCheck(ctx, path, []string{"pair", "list"}, os.Environ(), 1<<20); err != nil {
		return said("old-program", path, err.Error())
	}
	return nil
}

// plainAddress reports whether a phone could dial a: an IP address without
// a zone, or a name.
func plainAddress(a string) bool {
	if len(a) > phonewire.MaxAddress || a == "" {
		return false
	}
	if ip, err := netip.ParseAddr(a); err == nil {
		return ip.Zone() == ""
	}
	return a[0] != '-' && a[0] != '.' && !strings.ContainsFunc(a, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-' || r == '.' || r == '_')
	})
}

// ownAddresses are the addresses of the interfaces a phone may reach, in
// the order it should try them: those of a private network over the
// internet first (the shared range 100.64.0.0/10, and unique local IPv6
// addresses), which work from everywhere, then the local network, the
// name, and the public ones.
func ownAddresses() []string {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	shared := netip.MustParsePrefix("100.64.0.0/10")
	var ranks [5][]string
	add := func(rank int, a string) {
		if !slices.Contains(ranks[rank], a) {
			ranks[rank] = append(ranks[rank], a)
		}
	}
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || virtual(i.Name) {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			ip := p.Addr().Unmap().WithZone("")
			switch {
			case !ip.IsGlobalUnicast():
			case shared.Contains(ip):
				add(0, ip.String())
			case ip.Is4() && ip.IsPrivate():
				add(1, ip.String())
			case ip.IsPrivate():
				add(2, ip.String())
			default:
				add(4, ip.String())
			}
		}
	}
	if name, err := os.Hostname(); err == nil && strings.Contains(strings.TrimSuffix(name, "."), ".") && plainAddress(name) {
		add(3, strings.TrimSuffix(name, "."))
	}
	// The first three of a kind: an interface may have many IPv6 addresses.
	var out []string
	for _, r := range ranks {
		out = append(out, r[:min(len(r), 3)]...)
	}
	return out[:min(len(out), phonewire.MaxAddresses)]
}

// virtual reports whether the interface leads to machines inside this one.
func virtual(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "bridge", "podman", "cni", "flannel", "awdl", "llw", "lxc", "lxd"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ValidDeviceName reports whether name can be the name of a device.
func ValidDeviceName(name string) bool {
	return name != "" && len(name) <= phonewire.MaxName && name[0] != '-' && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// free reports why the name cannot be given to a new device. The caller
// holds the lock.
func (d Dir) free(name string) error {
	ds, err := d.devices()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ds.Devices, func(v phonewire.Device) bool { return v.Name == name }) {
		return said("name-taken", name)
	}
	if len(ds.Devices) >= phonewire.MaxDevices {
		return said("too-many", strconv.Itoa(len(ds.Devices)))
	}
	return nil
}

// Pair is `devtools pair <name>`: it shows a code, takes the keys of the
// phone that scanned it, and asks the user whether both show the same
// words. ctx ends with ctrl-c. Whatever ends it, the line of the throwaway
// key is gone afterwards.
func (o *Options) Pair(ctx context.Context, p PairOptions, t *Terminal) (err error) {
	if !ValidDeviceName(p.Name) {
		return said("bad-name")
	}
	if p.Keys != "" {
		return o.pairByHand(ctx, p, t)
	}
	if t.Confirm == nil {
		return said("no-terminal")
	}
	m, err := o.describe(ctx, p)
	if err != nil {
		return err
	}
	keys, err := o.Dir.keysFile(m.home)
	if err != nil {
		return err
	}
	sign, err := o.Dir.signKey(true)
	if err != nil {
		return err
	}
	ln, err := o.listen(p.Name, keys)
	if err != nil {
		return err
	}
	defer ln.Close()

	public, throwaway, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	code := phonewire.PairingCode{
		Expires: time.Now().Add(pairTime).Truncate(time.Second), HostKey: m.hostKey, Port: m.port, User: m.user, Machine: m.name, Addresses: m.addresses,
	}
	rand.Read(code.Pairing[:])
	copy(code.Throwaway[:], throwaway.Seed())
	pairing := hex.EncodeToString(code.Pairing[:])
	defer func() {
		// Also after an addKeyLine that failed half way: its line must not
		// stay.
		if _, e := o.Dir.removeKeyLines(keys, pairingLine); e != nil {
			err = errors.Join(err, said("left-line", keys, e.Error()))
		}
	}()
	if err := o.Dir.addKeyLine(keys, throwawayLine(m.program, pairing, code.Expires, public)); err != nil {
		return err
	}
	if err := show(t, code.String()); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	came := make(chan *enrollment)
	go accept(ctx, ln, pairing, came)
	e, keysMsg, err := firstKeys(ctx, came, code.Expires)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return said("expired", keys)
		}
		return err
	}
	defer e.conn.Close()
	tr := phonewire.Transcript{Pairing: code.Pairing, HostKey: code.HostKey}
	copy(tr.Throwaway[:], public)
	copy(tr.SignKey[:], sign.Public().(ed25519.PublicKey))
	return o.exchange(ctx, p, t, m, keys, tr, e, keysMsg, came)
}

// pairTime is how long a code can be used, and, once more, how long the
// user has to compare the words.
var pairTime = phonewire.PairingSeconds * time.Second

// listen opens the socket of the pairing, which is also what says that one
// runs: a second devtools pair finds it answered and gives up. Lines a
// pairing left that was killed are removed.
func (o *Options) listen(name, keys string) (net.Listener, error) {
	var ln net.Listener
	err := o.Dir.locked(func() error {
		if err := o.Dir.free(name); err != nil {
			return err
		}
		path := o.Dir.path(phonewire.PairSocket)
		if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
			conn.Close()
			return said("runs-already")
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		var err error
		if ln, err = net.Listen("unix", path); err != nil {
			return err
		}
		return os.Chmod(path, 0o600)
	})
	if err == nil {
		// Under a lock of its own. Another pairing finds the socket
		// answered, so the lines are those of pairings that have ended.
		_, err = o.Dir.removeKeyLines(keys, pairingLine)
	}
	if err != nil && ln != nil {
		ln.Close()
		ln = nil
	}
	return ln, err
}

// show prints the code: as a picture when the terminal has room for it,
// and as text always.
func show(t *Terminal, code string) error {
	qr, err := newQR(code)
	if err != nil {
		return err
	}
	fmt.Fprintln(t.Out)
	if (t.Width == 0 || t.Width >= qr.Width()) && (t.Height == 0 || t.Height > qr.Height()) {
		t.say("scan", strconv.Itoa(int((pairTime+time.Minute-1)/time.Minute)))
		fmt.Fprintf(t.Out, "\n%s\n", qr.Text())
		t.say("scan-text")
	} else {
		t.say("small", strconv.Itoa(qr.Width()), strconv.Itoa(qr.Height()+1))
	}
	fmt.Fprintf(t.Out, "\n%s\n\n", code)
	t.say("waiting")
	return nil
}

// firstKeys waits for the first channel that sends keys. One that ends
// before, a phone that changed from one address to the next, is no matter.
func firstKeys(ctx context.Context, came <-chan *enrollment, until time.Time) (*enrollment, proto.Msg, error) {
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	type first struct {
		e *enrollment
		m proto.Msg
	}
	got := make(chan first)
	for {
		select {
		case e := <-came:
			go func() {
				select {
				case m, ok := <-e.msgs:
					if ok {
						select {
						case got <- first{e, m}:
							return
						case <-ctx.Done():
						}
					}
				case <-ctx.Done():
				}
				e.conn.Close()
			}()
		case f := <-got:
			return f.e, f.m, nil
		case <-ctx.Done():
			return nil, proto.Msg{}, ctx.Err()
		}
	}
}

// exchange is the enrolment from the keys to the line in authorized_keys.
// Its error is what the user reads; the app was told before it returns.
func (o *Options) exchange(ctx context.Context, p PairOptions, t *Terminal, m machine, keys string, tr phonewire.Transcript, e *enrollment, first proto.Msg, came <-chan *enrollment) error {
	// refuse tells the app, as the err of the request id, or, when both
	// show the words, as enroll.refused.
	refuse := func(id uint64, code, kind string) error {
		text := ui.Phone(kind)
		if id > 0 {
			e.send(proto.ErrReply(id, code, text))
		} else {
			e.send(proto.Encode(phonewire.EnrollRefused{Code: code, Text: text}))
		}
		return errors.New(text)
	}
	var k phonewire.EnrollKeys
	if first.T != phonewire.TypeEnrollKeys || first.ID == 0 || first.Decode(&k) != nil {
		return refuse(max(first.ID, 1), phonewire.ErrInvalid, "bad-keys")
	}
	pub, err := parseSSHKey(k.SSHKey)
	if err != nil || !validPushKey(k.PushKey) || k.Name == "" || len(k.Name) > phonewire.MaxName || oneLine(k.Name, phonewire.MaxName) != k.Name {
		return refuse(first.ID, phonewire.ErrInvalid, "bad-keys")
	}
	copy(tr.SSHKey[:], k.SSHKey)
	copy(tr.PushKey[:], k.PushKey)
	tr.Name = k.Name
	rand.Read(tr.Challenge[:])
	if err := e.send(proto.OKReply(first.ID, phonewire.EnrollChallenge{Challenge: tr.Challenge[:], SignKey: tr.SignKey[:]})); err != nil {
		return said("lost")
	}

	// next waits for the next message of the app, while nobody else may
	// use the code.
	timer := time.NewTimer(pairTime)
	defer timer.Stop()
	next := func(answer <-chan bool, id uint64) (m proto.Msg, yes bool, err error) {
		select {
		case m, ok := <-e.msgs:
			if !ok {
				return m, false, said("lost")
			}
			return m, false, nil
		case yes := <-answer:
			return proto.Msg{}, yes, nil
		case other := <-came:
			other.send(proto.Encode(phonewire.EnrollRefused{Code: phonewire.ErrExpired, Text: ui.Phone("second")}))
			other.conn.Close()
			return m, false, refuse(id, phonewire.CodeRefused, "second")
		case <-timer.C:
			return m, false, refuse(id, phonewire.ErrExpired, "lost")
		case <-ctx.Done():
			refuse(id, phonewire.CodeRefused, "refused")
			return m, false, ctx.Err()
		}
	}
	proofMsg, _, err := next(nil, 0)
	if err != nil {
		return err
	}
	var proof phonewire.EnrollProof
	h := sha256.Sum256(tr.ProofInput())
	if proofMsg.T != phonewire.TypeEnrollProof || proofMsg.ID == 0 || proofMsg.Decode(&proof) != nil || len(proof.Signature) != 64 ||
		!ecdsa.Verify(pub, h[:], bigInt(proof.Signature[:32]), bigInt(proof.Signature[32:])) {
		return refuse(max(proofMsg.ID, 1), phonewire.ErrInvalid, "bad-proof")
	}
	if err := e.send(proto.OKReply(proofMsg.ID, struct{}{})); err != nil {
		return said("lost")
	}

	words := tr.Words()
	fmt.Fprintln(t.Out)
	t.say("words", k.Name)
	fmt.Fprintf(t.Out, "\n    %s\n\n", strings.Join(words[:], "   "))
	answer := make(chan bool, 1)
	go func() { answer <- t.Confirm(ui.Phone("confirm")) }()
	extra, yes, err := next(answer, 0)
	if err != nil {
		fmt.Fprintln(t.Out)
		return err
	}
	if extra.T != "" { // the app has nothing to say any more
		fmt.Fprintln(t.Out)
		return refuse(0, phonewire.ErrInvalid, "bad-proof")
	}
	if !yes {
		return refuse(0, phonewire.CodeRefused, "refused")
	}

	dev := phonewire.Device{ID: randomID(), Name: p.Name, SSHKey: k.SSHKey, PushKey: k.PushKey, Paired: time.Now().UnixMilli()}
	old, err := o.Dir.add(dev)
	if err == nil {
		if err = o.Dir.addKeyLine(keys, keyLine(m.program, p.From, dev.ID, dev.Name, dev.SSHKey)); err != nil {
			// Not paired by half: without its line the phone cannot log in.
			_, e := o.Dir.revoke([]string{dev.ID})
			err = errors.Join(err, e)
		}
	}
	if err != nil {
		e.send(proto.Encode(phonewire.EnrollRefused{Code: phonewire.ErrInternal, Text: oneLine(err.Error(), phonewire.MaxErrorText)}))
		return err
	}
	o.Dir.Log(dev.ID, "paired", dev.Name, oneLine(k.App, 64))
	_, lineErr := o.Dir.removeKeyLines(keys, pairingLine) // Pair tells when this fails
	if lineErr != nil {
		o.Dir.Log(dev.ID, "the line of the pairing stays:", lineErr.Error())
	}
	e.send(proto.Encode(phonewire.EnrollDone{Device: dev.ID, Name: dev.Name}))
	t.say("paired", dev.Name, keys)
	o.retire(m.home, old, t)
	t.say("remove-hint", dev.Name)
	return nil
}

func parseSSHKey(b []byte) (*ecdsa.PublicKey, error) {
	if len(b) != phonewire.SSHKeyLen {
		return nil, phonewire.ErrCode
	}
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), b)
}

// validPushKey reports whether b is an X25519 key one can encrypt to: a
// point of low order gives everybody the same secret.
func validPushKey(b []byte) bool {
	pub, err := ecdh.X25519().NewPublicKey(b)
	if err != nil {
		return false
	}
	own, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return false
	}
	_, err = own.ECDH(pub)
	return err == nil
}

// add writes the device to devices.json and returns the entries with the
// same key, which are revoked with it: the same phone, paired again.
func (d Dir) add(dev phonewire.Device) (old []phonewire.Device, err error) {
	err = d.locked(func() error {
		if err := d.free(dev.Name); err != nil {
			return err
		}
		ds, err := d.devices()
		if err != nil {
			return err
		}
		ds.Devices = slices.DeleteFunc(ds.Devices, func(v phonewire.Device) bool {
			if string(v.SSHKey) != string(dev.SSHKey) {
				return false
			}
			old = append(old, v)
			ds.Revoked = append(ds.Revoked, phonewire.Revoked{ID: v.ID, At: time.Now().UnixMilli(), Name: v.Name})
			return true
		})
		ds.Devices = append(ds.Devices, dev)
		return d.writeDevices(ds)
	})
	return old, err
}

// pairByHand adds the phone whose keys the user copied from the app, and
// prints the line for authorized_keys, which the user declares, and the
// text for the app.
func (o *Options) pairByHand(ctx context.Context, p PairOptions, t *Terminal) error {
	k, err := phonewire.ParseKeysCode(p.Keys)
	if err != nil {
		return said("bad-code")
	}
	if _, err := parseSSHKey(k.SSHKey[:]); err != nil || !validPushKey(k.PushKey[:]) {
		return said("bad-keys")
	}
	m, err := o.describe(ctx, p)
	if err != nil {
		return err
	}
	sign, err := o.Dir.signKey(true)
	if err != nil {
		return err
	}
	dev := phonewire.Device{ID: randomID(), Name: p.Name, SSHKey: k.SSHKey[:], PushKey: k.PushKey[:], Paired: time.Now().UnixMilli()}
	old, err := o.Dir.add(dev)
	if err != nil {
		return err
	}
	o.Dir.Log(dev.ID, "paired", dev.Name, "by hand")
	code := phonewire.MachineCode{HostKey: m.hostKey, Port: m.port, User: m.user, Machine: m.name, Addresses: m.addresses}
	hex.Decode(code.Device[:], []byte(dev.ID))
	copy(code.SignKey[:], sign.Public().(ed25519.PublicKey))
	t.say("declare", dev.Name)
	fmt.Fprintf(t.Out, "\n%s\n\n", keyLine(m.program, p.From, dev.ID, dev.Name, dev.SSHKey))
	t.say("machine-code")
	fmt.Fprintf(t.Out, "\n%s\n\n", code)
	o.retire(m.home, old, t)
	t.say("remove-hint", dev.Name)
	return nil
}
