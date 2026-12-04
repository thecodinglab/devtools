package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
	"unicode/utf8"

	"devtools/internal/clipboard"
	"devtools/internal/proto"
	"devtools/internal/session"
)

// Pasting the clipboard as files (capability drop, proto/drop.go). A window
// sends the files of its clipboard with drop.put; the reader writes them
// into a directory of their own under Options.PasteDir and, on drop.paste,
// pastes their paths into the pane, where a coding agent opens them on this
// machine. Like input, both are handled in the reader: writing a large file
// does not hold the loop, only the connection that sends it.
//
// A drop that was pasted stays for DropLife and is removed after it; one
// that was not (the window started another, failed, or went away) is
// removed at once. Nothing else is ever written there.

// DropLife is how long the files of a pasted drop stay. A coding agent
// reads an image when it is pasted or when the message is sent; a few
// hours cover a message that is written slowly.
const DropLife = 12 * time.Hour

// dropPrune is how often the paste directory is swept for old drops.
const dropPrune = time.Hour

// dropState is the drop of a connection that was not pasted yet; the
// reader's, like pasting.
type dropState struct {
	id      string
	dir     string
	names   []string // the files, in the order they were started
	size    int64
	touched time.Time // the last drop.put; a drop left alone for Options.DropIdle is let go of
}

// dropStore bounds the bytes of every drop under the paste directory
// together; the oldest pasted drops go first when a new one would pass it.
const dropStore = 256 << 20

// inDrop handles drop.put and drop.paste in the reader; false when this
// server has no paste directory, so the loop answers them unsupported.
func (s *Server) inDrop(cn *conn, m proto.Msg) bool {
	if s.o.PasteDir == "" {
		return false
	}
	if m.ID == 0 {
		return true // a request sent as a notification: nobody to answer
	}
	if cn.kind != proto.KindInteractive {
		cn.lane.Send(proto.ErrReply(m.ID, proto.CodeInvalid, m.T+" is not allowed on a one-shot connection"))
		return true
	}
	var reply proto.Msg
	switch m.T {
	case proto.TypeDropPut:
		reply = s.dropPut(cn, m)
	case proto.TypeDropPaste:
		reply = s.dropPaste(cn, m)
	}
	if !cn.lane.Send(reply) {
		cn.nc.Close()
	}
	return true
}

// dropPut answers drop.put. Any refusal lets go of the connection's drop:
// the window gives up on it anyway.
func (s *Server) dropPut(cn *conn, m proto.Msg) proto.Msg {
	fail := func(code, text string) proto.Msg {
		s.letGoDrop(cn)
		return proto.ErrReply(m.ID, code, text)
	}
	var q proto.DropPut
	if err := m.Decode(&q); err != nil {
		return fail(proto.CodeInvalid, "the request drop.put does not decode")
	}
	if !validDropName(q.Name) {
		return fail(proto.CodeInvalid, "the file name "+quoteName(q.Name)+" cannot be used")
	}
	if len(q.Data) > proto.MaxDropChunk {
		return fail(proto.CodeLimit, "a chunk is larger than 1 MiB")
	}
	if q.Drop == "" {
		s.letGoDrop(cn)
		d, err := s.newDrop()
		if err != nil {
			s.log.Warn("drop: cannot start one", "err", err.Error())
			return proto.ErrReply(m.ID, proto.CodeInternal, "cannot write the files: "+err.Error())
		}
		cn.drop = d
	} else if cn.drop == nil || cn.drop.id != q.Drop {
		return fail(proto.CodeInvalid, "no drop "+quoteName(q.Drop)+" is open on this connection")
	}
	d := cn.drop
	if d.size+int64(len(q.Data)) > proto.MaxDrop {
		return fail(proto.CodeLimit, "the files are larger than 32 MiB together")
	}
	flag := os.O_WRONLY | os.O_APPEND
	if q.Append {
		if len(d.names) == 0 || d.names[len(d.names)-1] != q.Name {
			return fail(proto.CodeInvalid, "there is no file "+quoteName(q.Name)+" to append to")
		}
	} else {
		for _, n := range d.names {
			if n == q.Name {
				return fail(proto.CodeInvalid, "the drop has a file "+quoteName(q.Name)+" already")
			}
		}
		if len(d.names) >= proto.MaxDropFiles {
			return fail(proto.CodeLimit, "a drop holds at most 32 files")
		}
		flag |= os.O_CREATE | os.O_EXCL
	}
	if err := writeDropFile(filepath.Join(d.dir, q.Name), flag, q.Data); err != nil {
		s.log.Warn("drop: cannot write a file", "err", err.Error())
		return fail(proto.CodeInternal, "cannot write the file: "+unwrapPathErr(err))
	}
	if !q.Append {
		d.names = append(d.names, q.Name)
	}
	d.size += int64(len(q.Data))
	d.touched = time.Now()
	return proto.OKReply(m.ID, proto.DropPutResult{Drop: d.id})
}

// dropPaste answers drop.paste: the drop's paths go into the pane as one
// paste, like input.paste, and the drop is complete. A refusal lets go of
// the drop, as for drop.put.
func (s *Server) dropPaste(cn *conn, m proto.Msg) proto.Msg {
	fail := func(code, text string) proto.Msg {
		s.letGoDrop(cn)
		return proto.ErrReply(m.ID, code, text)
	}
	var q proto.DropPaste
	if err := m.Decode(&q); err != nil {
		return fail(proto.CodeInvalid, "the request drop.paste does not decode")
	}
	d := cn.drop
	if d == nil || d.id != q.Drop || len(d.names) == 0 {
		return fail(proto.CodeInvalid, "no drop "+quoteName(q.Drop)+" with files is open on this connection")
	}
	s.inputMu.RLock()
	defer s.inputMu.RUnlock()
	if s.gated {
		return fail(proto.CodeBusy, "the server is upgrading")
	}
	var h *handle
	if v := cn.viewp.Load(); v != nil {
		h = v.panes[q.Pane]
	}
	var p Pane
	if h != nil {
		p = h.pane()
	}
	if p == nil {
		return fail(proto.CodeNoPane, "pane "+session.Sanitize(q.Pane, 32)+" is not shown")
	}
	paths := make([]string, len(d.names))
	for i, n := range d.names {
		paths[i] = filepath.Join(d.dir, n)
	}
	now := time.Now()
	s.post(func(c *core) {
		if !cn.gone {
			c.interacted(cn)
			cn.activeAt(now)
		}
	})
	h.endScroll(cn)
	// a paste of the window that is still open on the pane takes the text
	// in; otherwise it is a paste of its own
	open := cn.pasting[h.id]
	if !p.Paste(clipboard.Paste(paths), !open, !open) {
		return fail(proto.CodeNoPane, "the program of pane "+session.Sanitize(q.Pane, 32)+" has ended")
	}
	// pasted: the files stay for DropLife from now
	os.Chtimes(d.dir, now, now)
	cn.drop = nil
	return proto.OKReply(m.ID, proto.DropPasteResult{Paths: paths})
}

// idleDrop lets go of the connection's drop that waited Options.DropIdle
// for its next drop.put; the reader calls it for every message, pings
// among them.
func (s *Server) idleDrop(cn *conn) {
	if cn.drop != nil && time.Since(cn.drop.touched) > s.o.DropIdle {
		s.letGoDrop(cn)
	}
}

// endDrops lets go of the connection's drop when its reader ends.
func (s *Server) endDrops(cn *conn) {
	if s.o.PasteDir != "" {
		s.letGoDrop(cn)
	}
}

// letGoDrop removes the connection's drop that was not pasted.
func (s *Server) letGoDrop(cn *conn) {
	if cn.drop == nil {
		return
	}
	os.RemoveAll(cn.drop.dir)
	cn.drop = nil
}

// newDrop makes the directory of a new drop: a random name under the paste
// directory, which is made with mode 0700 when it is missing. Drops older
// than DropLife are swept first, and the oldest ones while the drops
// together would leave no room for a full new one under dropStore.
func (s *Server) newDrop() (*dropState, error) {
	base := s.o.PasteDir
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	for _, dir := range []string{filepath.Dir(base), base} {
		if err := privateDir(dir); err != nil {
			return nil, err
		}
	}
	pruneDrops(base, time.Now().Add(-DropLife), dropStore-proto.MaxDrop)
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(b[:])
	dir := filepath.Join(base, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	return &dropState{id: id, dir: dir, touched: time.Now()}, nil
}

// privateDir checks that dir is a directory of this user and sets it to
// mode 0700 when it is not.
func privateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New(dir + " is not a directory")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Getuid()) {
		return errors.New(dir + " belongs to another user")
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// pruneDrops removes the drops under base last changed (pasted) before
// cut, then the oldest others while all of them hold more than keep bytes.
// Only directories with the name of a drop are touched, and only in a
// base that is a directory of this user, not a link to one.
func pruneDrops(base string, cut time.Time, keep int64) {
	if privateDir(base) != nil {
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type drop struct {
		path string
		at   time.Time
		size int64
	}
	var drops []drop
	var total int64
	for _, e := range entries {
		if !e.IsDir() || !isDropID(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(base, e.Name())
		if fi.ModTime().Before(cut) {
			os.RemoveAll(path)
			continue
		}
		d := drop{path: path, at: fi.ModTime(), size: dirSize(path)}
		drops = append(drops, d)
		total += d.size
	}
	slices.SortFunc(drops, func(a, b drop) int { return a.at.Compare(b.at) })
	for _, d := range drops {
		if total <= keep {
			break
		}
		os.RemoveAll(d.path)
		total -= d.size
	}
}

// dirSize is the bytes of the files directly in dir.
func dirSize(dir string) int64 {
	entries, _ := os.ReadDir(dir)
	var n int64
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
	}
	return n
}

// sweepDrops removes old drops every dropPrune until the server ends.
func (s *Server) sweepDrops() {
	for {
		pruneDrops(s.o.PasteDir, time.Now().Add(-DropLife), dropStore)
		select {
		case <-s.quit:
			return
		case <-time.After(dropPrune):
		}
	}
}

func isDropID(name string) bool {
	if len(name) != 16 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// writeDropFile writes data to the file at path, opened with flag and mode
// 0600.
func writeDropFile(path string, flag int, data []byte) error {
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// validDropName reports whether name can be a file of a drop: one path
// element of UTF-8 without control characters, which would reach the pane
// in the paste.
func validDropName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > proto.MaxDropName || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r == '/' || r < 0x20 || (r >= 0x7f && r < 0xa0) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

// quoteName is s quoted for an error text, without its control characters.
func quoteName(s string) string {
	return `"` + session.Sanitize(s, 64) + `"`
}

// unwrapPathErr is the reason of a path error without the path, which
// names the private directory.
func unwrapPathErr(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}
