package phone

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/phone/phonewire"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// Dir is <state>/phone, the directory of phonewire/files.go.
type Dir struct{ root string }

// Resolve returns the directory in the state directory of this user.
func Resolve() (Dir, error) {
	st, err := proto.StateDir()
	if err != nil {
		return Dir{}, err
	}
	return Dir{filepath.Join(st, proto.PhoneDirName)}, nil
}

// At returns the directory at root, an absolute path.
func At(root string) Dir { return Dir{filepath.Clean(root)} }

func (d Dir) path(name string) string { return filepath.Join(d.root, name) }

// make creates the directory and that of the channels, mode 0700, and
// makes sure that both are this user's own.
func (d Dir) make() error {
	for _, dir := range []string{d.root, d.path(phonewire.ChannelsDir)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s is not a directory of yours", dir)
		}
		if fi.Mode().Perm() != 0o700 {
			if err := os.Chmod(dir, 0o700); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockTime bounds how long the lock is waited for: whoever holds it writes
// a few small files.
const lockTime = 5 * time.Second

// locked runs fn with LockFile held. The context of a caller that gives up
// does not count: a change that was begun is finished.
func (d Dir) locked(fn func() error) error {
	if err := d.make(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), lockTime)
	defer cancel()
	f, err := platform.LockWait(ctx, d.path(phonewire.LockFile))
	if err != nil {
		return err
	}
	defer f.Close()
	return fn()
}

// readFile reads name whole, at most MaxPhoneFile bytes; ok false when it
// does not exist. Anything but a regular file is an error.
func (d Dir) readFile(name string) (b []byte, ok bool, err error) {
	return readBounded(d.path(name), phonewire.MaxPhoneFile)
}

func readBounded(path string, max int64) (b []byte, ok bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, false, err
	} else if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	b, err = io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > max {
		return nil, false, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return b, true, nil
}

// readJSON reads name into v; a file that is missing leaves v as it is.
func (d Dir) readJSON(name string, v any) error {
	b, ok, err := d.readFile(name)
	if err != nil || !ok {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", d.path(name), err)
	}
	return nil
}

// writeJSON replaces name with v.
func (d Dir) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if len(b) >= phonewire.MaxPhoneFile {
		return fmt.Errorf("%s would be larger than %d bytes", d.path(name), phonewire.MaxPhoneFile)
	}
	return writeAtomic(d.path(name), append(b, '\n'), 0o600)
}

// writeAtomic replaces the file at path, which is no symlink, with b and
// the mode: a reader finds the old file or the new one, whole.
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	next, err := writeBeside(path, b, mode)
	if err != nil {
		return err
	}
	return replace(path, next)
}

// writeBeside is the first half of writeAtomic: it writes b to a new file
// in the directory of path, down to the disk, and returns its name.
func writeBeside(path string, b []byte, mode os.FileMode) (next string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(b); err != nil {
		return "", err
	}
	if err = f.Chmod(mode); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	return f.Name(), f.Close()
}

// replace is the second half: next takes the place of path.
func replace(path, next string) error {
	err := os.Rename(next, path)
	if err != nil {
		os.Remove(next)
	}
	return err
}

// devices reads devices.json. A version this build does not know, and a
// device that is none, are errors: it is never taken as empty.
func (d Dir) devices() (phonewire.Devices, error) {
	ds := phonewire.Devices{Version: phonewire.DevicesVersion}
	if err := d.readJSON(phonewire.DevicesFile, &ds); err != nil {
		return ds, err
	}
	if ds.Version != phonewire.DevicesVersion {
		return ds, fmt.Errorf("%s has version %d, this build of devtools reads %d", d.path(phonewire.DevicesFile), ds.Version, phonewire.DevicesVersion)
	}
	for _, v := range ds.Devices {
		if !phonewire.ValidID(v.ID) || len(v.SSHKey) != phonewire.SSHKeyLen || len(v.PushKey) != phonewire.KeyLen {
			return ds, fmt.Errorf("%s names a device that is none", d.path(phonewire.DevicesFile))
		}
	}
	return ds, nil
}

func (d Dir) writeDevices(ds phonewire.Devices) error {
	if ds.Devices == nil {
		ds.Devices = []phonewire.Device{}
	}
	if n := len(ds.Revoked) - phonewire.MaxRevoked; n > 0 {
		ds.Revoked = ds.Revoked[n:]
	}
	// What is remembered of removed devices never keeps one from being
	// removed: an id in neither list is refused too.
	for len(ds.Revoked) > 0 {
		b, err := json.MarshalIndent(ds, "", "  ")
		if err != nil {
			return err
		}
		if len(b) < phonewire.MaxPhoneFile {
			break
		}
		ds.Revoked = ds.Revoked[(len(ds.Revoked)+1)/2:]
	}
	return d.writeJSON(phonewire.DevicesFile, ds)
}

// Devices lists the paired devices.
func (d Dir) Devices() ([]phonewire.Device, error) {
	ds, err := d.devices()
	return ds.Devices, err
}

// pushState reads push.json.
func (d Dir) pushState() (phonewire.PushState, error) {
	var ps phonewire.PushState
	err := d.readJSON(phonewire.PushFile, &ps)
	if ps.Devices == nil {
		ps.Devices = map[string]phonewire.PushDevice{}
	}
	return ps, err
}

// writePush writes push.json, without the devices that are not paired, and
// wanted.json made from it. The caller holds the lock.
func (d Dir) writePush(ps phonewire.PushState, ds phonewire.Devices) error {
	for id := range ps.Devices {
		if !slices.ContainsFunc(ds.Devices, func(v phonewire.Device) bool { return v.ID == id }) {
			delete(ps.Devices, id)
		}
	}
	if err := d.writeJSON(phonewire.PushFile, ps); err != nil {
		return err
	}
	return d.writeJSON(proto.PushWantedName, wantedOf(ps))
}

// wantedOf is the union of what the devices asked for.
func wantedOf(ps phonewire.PushState) proto.PushWanted {
	var w proto.PushWanted
	follow, acts := map[string]bool{}, map[string]bool{}
	for _, p := range ps.Devices {
		if p.Set.Notifications != nil {
			w.Notify = true
			for _, id := range p.Set.Follow {
				follow[id] = true
			}
		}
		for _, a := range p.Set.Activities {
			acts[a.Conversation] = true
		}
	}
	list := func(m map[string]bool) []string {
		var ids []string
		for id := range m {
			if store.Valid(id) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}
	w.Follow, w.Activities = list(follow), list(acts)
	return w
}

// changePush has fn change the part of the device id in push.json, under
// the lock. A device that is not paired any more is left out: errGone.
func (d Dir) changePush(id string, fn func(*phonewire.PushDevice)) error {
	return d.locked(func() error {
		ds, err := d.devices()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(ds.Devices, func(v phonewire.Device) bool { return v.ID == id }) {
			return errGone
		}
		ps, err := d.pushState()
		if err != nil {
			return err
		}
		p := ps.Devices[id]
		fn(&p)
		ps.Devices[id] = p
		return d.writePush(ps, ds)
	})
}

var errGone = errors.New("the device was removed")

// Log adds one line to the log: the time and words, never content. The
// older half is dropped once the file is MaxPhoneFile long. A log that
// cannot be written stops nothing.
func (d Dir) Log(words ...string) {
	line := time.Now().Format(time.RFC3339) + " " + strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.Join(words, " ")) + "\n"
	path := d.path(phonewire.LogFile)
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Size()+int64(len(line)) > phonewire.MaxPhoneFile {
		d.locked(func() error {
			b, ok, err := readBounded(path, 2*phonewire.MaxPhoneFile)
			if err != nil || !ok || len(b)+len(line) <= phonewire.MaxPhoneFile {
				return err // another one dropped it meanwhile
			}
			b = b[len(b)/2:]
			if i := strings.IndexByte(string(b), '\n'); i >= 0 {
				b = b[i+1:]
			}
			return writeAtomic(path, b, 0o600)
		})
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	f.WriteString(line)
	f.Close()
}

// --- the running channels ---

func (d Dir) channelPath(pid int) string {
	return filepath.Join(d.path(phonewire.ChannelsDir), strconv.Itoa(pid)+".json")
}

// maxChannelFiles bounds the files of channels that are looked at.
const maxChannelFiles = 4096

// channels lists the channels that run, or may, and removes the files of
// those that do not. What cannot be read is told in err beside the others:
// it may be a channel of the device that is being removed. The caller holds
// the lock.
func (d Dir) channels() (cs []phonewire.Channel, err error) {
	f, err := os.Open(d.path(phonewire.ChannelsDir))
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(maxChannelFiles)
	f.Close()
	if errors.Is(err, io.EOF) {
		err = nil
	}
	for _, name := range names {
		digits, ok := strings.CutSuffix(name, ".json")
		pid, e := strconv.Atoi(digits)
		if !ok || e != nil || pid <= 0 {
			continue
		}
		var c phonewire.Channel
		file := filepath.Join(phonewire.ChannelsDir, name)
		b, ok, e := d.readFile(file)
		if e == nil && !ok {
			continue // the channel ended just now
		}
		if e == nil {
			e = json.Unmarshal(b, &c)
		}
		if e == nil && (c.Pid != pid || c.Device == "") {
			e = errors.New("it names no channel")
		}
		switch {
		case e != nil && !noProcess(pid):
			err = errors.Join(err, fmt.Errorf("%s, of a process that runs, cannot be read: %w", d.path(file), e))
		case e != nil || runs(c) == ended:
			os.Remove(d.channelPath(pid))
		default:
			cs = append(cs, c)
		}
	}
	return cs, err
}

// processRuns is platform.Running; tests have it fail.
var processRuns = platform.Running

// noProcess reports whether it is certain that no process of this user has
// the pid.
func noProcess(pid int) bool {
	err := syscall.Kill(pid, 0)
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}

// life is what is known of the process of a channel.
type life int

const (
	ended   life = iota // it has gone, whoever has its pid now
	running             // it runs
	unknown             // the system does not say, for now
)

// runs says whether the process of the channel still is that process.
func runs(c phonewire.Channel) life {
	on, err := processRuns(c.Pid, c.Start)
	switch {
	case err == nil && on:
		return running
	case err == nil || noProcess(c.Pid):
		return ended
	}
	return unknown
}

// begin opens a channel of the device id: it looks the device up, counts
// its channels and writes the channel's file, all under the lock that
// Remove revokes under. So the channel sees the revocation or is seen by
// it. end removes the file.
func (d Dir) begin(id string, cmd phonewire.Command) (dev phonewire.Device, end func(), err error) {
	pid := os.Getpid()
	err = d.locked(func() error {
		ds, err := d.devices()
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ds.Revoked, func(r phonewire.Revoked) bool { return r.ID == id }) {
			return &CallError{phonewire.ErrRevoked, "this phone was removed from the machine"}
		}
		i := slices.IndexFunc(ds.Devices, func(v phonewire.Device) bool { return v.ID == id })
		if i < 0 {
			return &CallError{phonewire.ErrUnknownDevice, "this phone is not paired with the machine"}
		}
		dev = ds.Devices[i]
		cs, err := d.channels()
		if err != nil {
			return err
		}
		n := 0 // one that may run counts
		for _, c := range cs {
			if c.Device == id {
				n++
			}
		}
		if n >= phonewire.MaxChannels {
			return &CallError{phonewire.ErrBusy, fmt.Sprintf("%d channels of this phone run already", n)}
		}
		start, err := platform.StartTime(pid)
		if err != nil {
			return err
		}
		return d.writeJSON(filepath.Join(phonewire.ChannelsDir, strconv.Itoa(pid)+".json"),
			phonewire.Channel{Device: id, Start: start, Command: cmd.String(), Pid: pid, At: time.Now().UnixMilli()})
	})
	return dev, func() { os.Remove(d.channelPath(pid)) }, err
}

// killWait is how long a channel has to end after a SIGTERM.
const killWait = 500 * time.Millisecond

// endChannels ends the channels cs and returns those that still run, or
// may: a process is sent a signal only once it is certain that it is the
// channel's.
func endChannels(cs []phonewire.Channel) (left []phonewire.Channel) {
	left = slices.Clone(cs)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		sent := map[int]bool{}
		for deadline := time.Now().Add(killWait); ; time.Sleep(5 * time.Millisecond) {
			left = slices.DeleteFunc(left, func(c phonewire.Channel) bool {
				l := runs(c)
				if l == running && !sent[c.Pid] {
					syscall.Kill(c.Pid, sig)
					sent[c.Pid] = true
				}
				return l == ended
			})
			if len(left) == 0 || time.Now().After(deadline) {
				break
			}
		}
	}
	return left
}

// signKey is the machine's key that signs its pushes. create makes it at
// the first pairing; it is never replaced, since every paired phone knows
// its public half.
func (d Dir) signKey(create bool) (key ed25519.PrivateKey, err error) {
	err = d.locked(func() error {
		seed, ok, err := d.readFile(phonewire.SignKeyFile)
		if err != nil {
			return err
		}
		switch {
		case ok && len(seed) == ed25519.SeedSize:
		case ok:
			return fmt.Errorf("%s is not a key", d.path(phonewire.SignKeyFile))
		case !create:
			return fmt.Errorf("%s is missing: pair the phone again", d.path(phonewire.SignKeyFile))
		default:
			seed = make([]byte, ed25519.SeedSize)
			rand.Read(seed)
			if err := writeAtomic(d.path(phonewire.SignKeyFile), seed, 0o600); err != nil {
				return err
			}
		}
		key = ed25519.NewKeyFromSeed(seed)
		return nil
	})
	return key, err
}
