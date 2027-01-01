package phone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/ui"
)

// ErrNotPaired: no paired device has the name.
var ErrNotPaired = errors.New("not paired")

// ErrLeft: what a removed device had open may still run. Another removal
// tries again to end it.
var ErrLeft = errors.New("not everything of the phone has ended")

// revoke moves the devices ids to the revoked ones, drops what they asked
// for from push.json and wanted.json, and ends the channels of every device
// that is not paired: theirs, and any an earlier removal could not end.
// None is missed, since a channel is registered under the lock this holds,
// after it found its device. It returns how many channels ended, and those
// that may run. An error of push.json does not stop it: a device that is
// revoked is sent nothing, since every push looks into devices.json. One of
// the channels' files, or a channel that is left, is ErrLeft.
func (d Dir) revoke(ids []string) (c closed, err error) {
	err = d.locked(func() error {
		ds, err := d.devices()
		if err != nil {
			return err
		}
		n := len(ds.Devices)
		ds.Devices = slices.DeleteFunc(ds.Devices, func(v phonewire.Device) bool {
			if !slices.Contains(ids, v.ID) {
				return false
			}
			ds.Revoked = append(ds.Revoked, phonewire.Revoked{ID: v.ID, At: time.Now().UnixMilli(), Name: v.Name, KeyHash: KeyHash(v)})
			return true
		})
		if len(ds.Devices) != n {
			if err := d.writeDevices(ds); err != nil {
				return err
			}
		}
		ps, pushErr := d.pushState()
		if pushErr == nil {
			pushErr = d.writePush(ps, ds)
		}
		cs, chErr := d.channels()
		cs = slices.DeleteFunc(cs, func(c phonewire.Channel) bool {
			return slices.ContainsFunc(ds.Devices, func(v phonewire.Device) bool { return v.ID == c.Device })
		})
		c.left = endChannels(cs)
		c.ended = len(cs) - len(c.left)
		for _, x := range cs {
			if !slices.ContainsFunc(c.left, func(l phonewire.Channel) bool { return l.Pid == x.Pid }) {
				os.Remove(d.channelPath(x.Pid))
			}
		}
		if chErr != nil {
			chErr = &wrapped{chErr.Error(), ErrLeft}
		}
		if len(c.left) > 0 {
			chErr = errors.Join(chErr, &wrapped{ui.Phone("left-running", c.pids()), ErrLeft})
		}
		return errors.Join(pushErr, chErr)
	})
	return c, err
}

// closed is what became of the channels of a device.
type closed struct {
	ended int
	left  []phonewire.Channel
}

func (c closed) pids() string {
	var pids []string
	for _, x := range c.left {
		pids = append(pids, strconv.Itoa(x.Pid))
	}
	return strings.Join(pids, ", ")
}

// KeyHash names the ssh key of a device to devtools pair remove on another
// machine, where the same phone may have another name.
func KeyHash(dev phonewire.Device) string {
	h := sha256.Sum256(dev.SSHKey)
	return hex.EncodeToString(h[:])
}

// Remove is `devtools pair remove <name>` on this machine: it removes the
// device of that name, and any whose key has the hash key; "" is none. The
// order is that of docs/mobile-protocol.md, section 4: from the first write
// on the phone is refused, whatever fails after it.
//
// For a phone that was removed before, also named by its id, it ends what
// that removal left and is ErrNotPaired, or ErrLeft while something may
// still run.
func (o *Options) Remove(name, key string, t *Terminal) (removed []phonewire.Device, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	ds, err := o.Dir.devices()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, v := range ds.Devices {
		if v.Name == name || key != "" && KeyHash(v) == key {
			removed = append(removed, v)
			ids = append(ids, v.ID)
		}
	}
	if len(ids) == 0 && len(ds.Revoked) == 0 {
		return nil, ErrNotPaired
	}
	c, err := o.Dir.revoke(ids)
	if len(ids) > 0 {
		if ds, e := o.Dir.Devices(); e != nil || slices.ContainsFunc(ds, func(v phonewire.Device) bool { return slices.Contains(ids, v.ID) }) {
			return removed, errors.Join(err, e) // nothing was removed
		}
	}
	for _, v := range removed {
		o.Dir.Log(v.ID, "removed", v.Name)
		t.say("removed", v.Name)
	}
	if c.ended > 0 {
		t.say("removed-open", strconv.Itoa(c.ended))
	}
	lines := removed
	for _, r := range ds.Revoked {
		if r.ID == name || r.Name != "" && r.Name == name || key != "" && r.KeyHash == key {
			lines = append(slices.Clip(lines), phonewire.Device{ID: r.ID, Name: r.Name})
		}
	}
	o.dropLines(home, lines, t)
	if len(removed) == 0 && err == nil {
		err = ErrNotPaired
	}
	return removed, err
}

// retire removes what is left of devices add revoked: their channels,
// pushes and lines.
func (o *Options) retire(home string, old []phonewire.Device, t *Terminal) {
	if len(old) == 0 {
		return
	}
	var ids []string
	for _, v := range old {
		ids = append(ids, v.ID)
		t.say("replaced", v.Name)
	}
	if _, err := o.Dir.revoke(ids); err != nil {
		o.Dir.Log("-", "revoke", err.Error())
		fmt.Fprintln(t.Out, err)
	}
	o.dropLines(home, old, t)
}

// dropLines takes the lines of the devices out of both files, and tells
// which are left: a line Nix declares is the user's to take out.
func (o *Options) dropLines(home string, devs []phonewire.Device, t *Terminal) {
	for _, path := range []string{o.Dir.path(phonewire.KeysFile), filepath.Join(home, ".ssh", "authorized_keys")} {
		for _, v := range devs {
			ours := deviceLine(v.ID)
			_, err := o.Dir.removeKeyLines(path, ours)
			if err == nil {
				continue
			}
			if errors.Is(err, errNix) {
				if b, ok, e := readBounded(path, maxKeys); e != nil || !ok || !slices.ContainsFunc(strings.Split(string(b), "\n"), ours) {
					continue
				}
				t.say("left-declared", path, "devtools:"+v.Name)
				continue
			}
			t.say("left-line", path, err.Error())
		}
	}
}

// List prints the paired devices: name, day and id.
func (o *Options) List(t *Terminal) error {
	ds, err := o.Dir.Devices()
	if err != nil {
		return err
	}
	for _, v := range ds {
		t.say("list", v.Name, ui.Date(time.UnixMilli(v.Paired)), v.ID)
	}
	return nil
}

// ListOpen prints the removed devices that other machines have not
// confirmed yet to have removed (RemoveOn).
func (o *Options) ListOpen(t *Terminal) error {
	ds, err := o.Dir.devices()
	if err != nil {
		return err
	}
	for _, r := range ds.Revoked {
		if len(r.Machines) > 0 {
			t.say("still-open", r.Name, ui.Date(time.UnixMilli(r.At)), strings.Join(r.Machines, ", "), r.ID)
		}
	}
	return nil
}

// ExitNotPaired is the exit status of devtools pair remove for a name that
// is not paired: --machines tells it from a failure over there.
const ExitNotPaired = 4

// RunOn runs `devtools <words>` on a machine of the config over ssh, as
// remote.Run does.
type RunOn func(ctx context.Context, machine string, words ...string) (code int, stderr string, err error)

// ask is one phone to remove on other machines.
type ask struct {
	id       string   // of its entry among the revoked devices, "" for none
	words    []string // of devtools
	machines []string
}

// asks is who is asked for what when the phone name is to be removed on
// machines too, after Remove took devs away here: of each of devs all of
// them. Of a phone removed before, named by its name or its id, those that
// have not confirmed it: by its key alone, since another phone may have the
// name by now; or all of them, if none was asked yet. A phone this machine
// knows nothing of has nothing but its name.
func (ds devicesFile) asks(machines []string, name string, devs []phonewire.Device) (out []ask) {
	remove := func(hash string, named bool) []string {
		words := []string{"pair", "remove"}
		if hash != "" {
			words = append(words, "--key-hash", hash)
		}
		if named {
			words = append(words, name)
		}
		return words
	}
	for _, v := range devs {
		out = append(out, ask{v.ID, remove(KeyHash(v), v.Name == name), machines})
	}
	var last *phonewire.Revoked
	for i, r := range ds.Revoked {
		if r.ID != name && r.Name != name || r.KeyHash == "" || slices.ContainsFunc(devs, func(v phonewire.Device) bool { return v.ID == r.ID }) {
			continue
		}
		last = &ds.Revoked[i]
		if len(r.Machines) > 0 {
			out = append(out, ask{r.ID, remove(r.KeyHash, false), slices.Clone(r.Machines)})
		}
	}
	switch {
	case len(out) > 0:
	case last != nil:
		out = append(out, ask{last.ID, remove(last.KeyHash, last.Name == name), machines})
	default:
		out = append(out, ask{"", remove("", true), machines})
	}
	return out
}

type devicesFile phonewire.Devices

// changeRevoked has fn change the entry of the removed device id.
func (d Dir) changeRevoked(id string, fn func(*phonewire.Revoked)) error {
	return d.locked(func() error {
		ds, err := d.devices()
		if err != nil {
			return err
		}
		for i := range ds.Revoked {
			if ds.Revoked[i].ID == id {
				fn(&ds.Revoked[i])
				return d.writeDevices(ds)
			}
		}
		return nil
	})
}

// RemoveOn runs devtools pair remove for the phone name on the other
// machines (asks), and returns those where it cannot be said to be done.
// They are kept with the key of the phone in devices.json, from before the
// first is asked until each has confirmed it, so that a later call goes on
// with them; err says that this failed.
func (o *Options) RemoveOn(ctx context.Context, run RunOn, machines []string, name string, devs []phonewire.Device, t *Terminal) (left []string, err error) {
	ds, err := o.Dir.devices()
	as := devicesFile(ds).asks(machines, name, devs)
	for _, a := range as {
		if a.id != "" {
			err = errors.Join(err, o.Dir.changeRevoked(a.id, func(r *phonewire.Revoked) { r.Machines = a.machines }))
		}
	}
	for _, a := range as {
		for _, m := range a.machines {
			if !o.removeOn(ctx, run, m, a.words, t) {
				if !slices.Contains(left, m) {
					left = append(left, m)
				}
				continue
			}
			if a.id != "" {
				err = errors.Join(err, o.Dir.changeRevoked(a.id, func(r *phonewire.Revoked) {
					r.Machines = slices.DeleteFunc(slices.Clone(r.Machines), func(x string) bool { return x == m })
				}))
			}
		}
	}
	return left, err
}

// Open reports whether a removal of the phone name, also its id, is kept
// that some machine has not confirmed: what a later RemoveOn goes on with.
func (o *Options) Open(name string) bool {
	ds, err := o.Dir.devices()
	return err == nil && slices.ContainsFunc(ds.Revoked, func(r phonewire.Revoked) bool {
		return (r.ID == name || r.Name == name) && len(r.Machines) > 0
	})
}

// Forget gives up on a machine that is to be asked no more to remove the
// phone name, also its id, which was removed here: one that is gone for
// good, or that the config names no more. It asks nobody and changes nothing
// of a paired phone. ErrNotPaired is that no such removal is open there.
func (o *Options) Forget(machine, name string, t *Terminal) error {
	var of []phonewire.Revoked
	err := o.Dir.locked(func() error {
		ds, err := o.Dir.devices()
		if err != nil {
			return err
		}
		for i, r := range ds.Revoked {
			if (r.ID == name || r.Name == name) && slices.Contains(r.Machines, machine) {
				ds.Revoked[i].Machines = slices.DeleteFunc(slices.Clone(r.Machines), func(x string) bool { return x == machine })
				of = append(of, r)
			}
		}
		if len(of) == 0 {
			return ErrNotPaired
		}
		return o.Dir.writeDevices(ds)
	})
	if err != nil {
		return err
	}
	for _, r := range of {
		o.Dir.Log(r.ID, "forgotten", r.Name, machine)
	}
	t.say("forgotten", machine, of[0].Name)
	return nil
}

// removeOn asks one machine, and reports whether it confirmed that the phone
// has no access there any more: it was removed, or a devtools that knows the
// command says that it is not paired. Nothing else is taken for that.
func (o *Options) removeOn(ctx context.Context, run RunOn, machine string, words []string, t *Terminal) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, stderr, err := run(ctx, machine, words...)
	switch {
	case err != nil:
		t.say("machine-failed", machine, oneLine(err.Error(), 200))
		return false
	case code == 0:
		t.say("machine-removed", machine)
	case code == ExitNotPaired:
		t.say("machine-not-paired", machine)
	case strings.Contains(stderr, "unknown command"):
		// The devtools on its PATH: the line of the phone may name another
		// (devtools pair --program).
		t.say("machine-old", machine)
		return false
	default:
		t.say("machine-failed", machine, oneLine(lastLine(stderr), 200))
		return false
	}
	return true
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}
