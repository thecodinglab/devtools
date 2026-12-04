package client

// Pasting the clipboard as files (paste-file, prefix ]): the window reads
// the clipboard of its own machine and pastes paths to it into the
// focused pane. Files copied in a file manager are pasted as their paths
// when the pane is on this machine. Everything else, and copied files for
// a pane of another machine, is sent to the pane's server as a drop
// (proto/drop.go): drop.put chunk by chunk, each after the reply to the
// one before so that keys still go through, then drop.paste, which pastes
// the paths of the files there.

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/clipboard"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/session"
	"devtools/internal/ui"
)

// clipboardTimeout bounds reading the clipboard and the copied files.
const clipboardTimeout = 30 * time.Second

// upload is a paste-file in progress: the clipboard is read, or its files
// are being sent.
type upload struct {
	gen    int
	target session.Target // the view it was started in; another one ends it
	pane   string         // the pane it was started in; the paths go there only
	files  []clipboard.File
	file   int // the file of the next chunk
	off    int // where in it the next chunk starts
	drop   string
}

// The messages of an upload.
type (
	clipRead struct { // the clipboard was read
		gen     int
		content clipboard.Content
		err     error
	}
	dropReply struct { // the reply to a drop.put or a drop.paste
		gen  int
		kind string
		msg  proto.Msg
	}
)

// SystemClipboard reads the clipboard of the desktop that env names
// (platform.SystemClipboard) in its best format (clipboard.Read).
func SystemClipboard(env []string) func(context.Context) (clipboard.Content, error) {
	return func(ctx context.Context) (clipboard.Content, error) {
		src, err := platform.SystemClipboard(env)
		if err != nil {
			return clipboard.Content{}, err
		}
		return clipboard.Read(ctx, src)
	}
}

// pasteFile starts reading the clipboard for the focused pane.
func (m *Model) pasteFile() tea.Cmd {
	if m.view != "showing" || m.focusedPane() == "" {
		return nil
	}
	if m.upload != nil {
		return m.setNotice(ui.Notice("not-pasted", "the last paste is still being sent"))
	}
	m.uploadGen++
	gen := m.uploadGen
	m.upload = &upload{gen: gen, target: m.target, pane: m.focusedPane()}
	read := m.o.Clipboard
	local := m.target.Machine == ""
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
		defer cancel()
		c, err := read(ctx)
		if err == nil && len(c.Paths) > 0 && !local {
			var files []clipboard.File
			files, err = clipboard.Load(c.Paths)
			c = clipboard.Content{Files: files}
		}
		return clipRead{gen: gen, content: c, err: err}
	}
}

// clipboardRead goes on with what the clipboard held.
func (m *Model) clipboardRead(r clipRead) tea.Cmd {
	up := m.upload
	if up == nil || up.gen != r.gen {
		return nil
	}
	if r.err != nil {
		m.upload = nil
		return m.setNotice(ui.Notice("not-pasted", reason(r.err)))
	}
	if cmd, ok := m.uploadGone(up); !ok {
		return cmd
	}
	if len(r.content.Paths) > 0 {
		// copied files of this machine, for a pane of this machine
		m.upload = nil
		if err := clipboard.Pasteable(r.content.Paths); err != nil {
			return m.setNotice(ui.Notice("not-pasted", reason(err)))
		}
		m.endScroll()
		for _, c := range chunks(clipboard.Paste(r.content.Paths), proto.MaxPaste) {
			m.fleet.InputIn(up.target, proto.Encode(proto.Paste{Pane: up.pane, Text: c.text, More: c.more}))
		}
		return nil
	}
	up.files = r.content.Files
	if len(up.files) == 0 {
		m.upload = nil
		return m.setNotice(ui.Notice("not-pasted", reason(clipboard.ErrEmpty)))
	}
	var total int
	for _, f := range up.files {
		total += len(f.Data)
	}
	var cmds []tea.Cmd
	if total > proto.MaxDropChunk {
		cmds = append(cmds, m.setNotice(ui.Notice("sending", mebibytes(total), m.machineName(up.target.Machine))))
	}
	return tea.Batch(append(cmds, m.sendChunk())...)
}

// sendChunk sends the next chunk of the upload's files.
func (m *Model) sendChunk() tea.Cmd {
	up := m.upload
	f := up.files[up.file]
	end := min(up.off+proto.MaxDropChunk, len(f.Data))
	q := proto.DropPut{Drop: up.drop, Name: f.Name, Append: up.off > 0, Data: f.Data[up.off:end]}
	up.off = end
	if up.off >= len(f.Data) {
		up.file, up.off = up.file+1, 0
	}
	return m.dropRequest(up.gen, q)
}

// dropRequest sends a request of the upload to the displayed server.
func (m *Model) dropRequest(gen int, v proto.Typed) tea.Cmd {
	kind := v.Type()
	reply := m.fleet.RequestIn(m.upload.target, proto.Request(m.newID(), v))
	return m.hk.Await(reply, func(msg proto.Msg) tea.Msg { return dropReply{gen: gen, kind: kind, msg: msg} })
}

// dropReplied goes on after a reply: the next chunk, the paste, or the end.
func (m *Model) dropReplied(r dropReply) tea.Cmd {
	up := m.upload
	if up == nil || up.gen != r.gen {
		return nil
	}
	rep, ok := proto.AsReply(r.msg)
	if !ok || !rep.OK {
		m.upload = nil
		if rep.Code == proto.CodeLost {
			return m.setNotice(ui.Notice("not-pasted", rep.Text))
		}
		return m.setNotice(ui.Notice("refused", m.machineName(up.target.Machine), rep.Text))
	}
	if r.kind == proto.TypeDropPaste {
		m.upload = nil
		return nil
	}
	if cmd, ok := m.uploadGone(up); !ok {
		return cmd
	}
	var res proto.DropPutResult
	if r.msg.Decode(&res) != nil || res.Drop == "" {
		m.upload = nil
		return m.setNotice(ui.Notice("not-pasted", "the server did not name the drop"))
	}
	up.drop = res.Drop
	if up.file < len(up.files) {
		return m.sendChunk()
	}
	m.endScroll()
	return m.dropRequest(up.gen, proto.DropPaste{Drop: up.drop, Pane: up.pane})
}

// uploadGone ends the upload when its view is not displayed any more, a
// switch runs, or the focus left its pane: the paths would go to another
// server or another program. ok is false then.
func (m *Model) uploadGone(up *upload) (tea.Cmd, bool) {
	switch {
	case m.view != "showing" || m.pending || m.target.Machine != up.target.Machine || m.target.Session != up.target.Session:
		m.upload = nil
		return m.setNotice(ui.Notice("not-pasted", "the session changed")), false
	case m.focusedPane() != up.pane:
		m.upload = nil
		return m.setNotice(ui.Notice("not-pasted", "the focus moved to another pane")), false
	}
	return nil, true
}

// reason is the words of why the clipboard is not pasted.
func reason(err error) string {
	var folder clipboard.FolderError
	switch {
	case errors.As(err, &folder):
		return folder.Name + " is a folder"
	case errors.Is(err, platform.ErrNoClipboard):
		return "no clipboard can be read here"
	case errors.Is(err, context.DeadlineExceeded):
		return "reading the clipboard took too long"
	}
	return err.Error()
}

// mebibytes is n bytes in MiB, one decimal under 10.
func mebibytes(n int) string {
	v := float64(n) / (1 << 20)
	if v < 10 {
		return fmt.Sprintf("%.1f MiB", v)
	}
	return fmt.Sprintf("%.0f MiB", v)
}
