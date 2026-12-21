package tui

import (
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/screen"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The preview pane and the delete of the conversation picker (picker.go).
//
// The preview. On a picker at least previewMinW wide, the right part shows
// the last messages of the highlighted conversation, the user's and the
// agent's, newest at the bottom, each cut to a few lines. It reads them
// through the PreviewFunc it is given, never a file itself, and lazily:
// once the highlight has stayed on a result for previewDebounce, on a
// goroutine of a command, on a context of its own that the next move of
// the highlight, a new search or the end of the picker cancels, in the
// picker's searchGroup like the searches, so that the program's end waits
// for it. A preview is taken only when it answers the result highlighted
// now. Only a conversation of devtools ai of this machine has one: the
// item log is devtools' own, and another machine's is read there.
//
// The delete. alt+x on the highlighted result asks, in the footer, to be
// pressed again, and the second alt+x on the same result deletes the
// conversation through the RemoveFunc (store.Dir.Remove: its record, its
// item log, its draft and every other file of it); any other key, a move
// included, takes the question back. A conversation that runs, of another
// machine or of Claude Code or Codex alone (not devtools'), is refused
// with the reason; RemoveFunc refuses one whose host started meanwhile
// (store.ErrBusy). A conversation deleted leaves the list.

// previewMinW is the narrowest picker that shows the preview pane.
const previewMinW = 120

// previewDebounce is how long the highlight stays on a result before its
// preview is read: scrolling through the list reads nothing.
const previewDebounce = 120 * time.Millisecond

// The bounds of the preview: the messages it shows, the lines of each,
// and the bytes of the end of the item log the PreviewFunc of the CLI
// reads for them.
const (
	previewMessages = 6
	previewLines    = 4
	PreviewBytes    = 256 << 10
)

// PreviewFunc reads the newest items of the conversation r, for the
// preview pane: the entries of the end of its item log, in order. It heeds
// ctx, which the picker cancels when the highlight moves on.
type PreviewFunc func(ctx context.Context, r index.Result) ([]harness.Item, error)

// RemoveFunc deletes the conversation r and its files, for alt+x pressed
// twice; it refuses one whose host runs. It heeds ctx.
type RemoveFunc func(ctx context.Context, r index.Result) error

// pickPreview is the preview of the result ref: its items once read, or
// why not; loading while the read gen is on its way, which cancel gives
// up.
type pickPreview struct {
	ref     index.Ref
	gen     uint64
	items   []harness.Item
	err     error
	loading bool
	cancel  context.CancelFunc
}

// pickPreviewMsg is the answer of the read of the preview of ref.
type pickPreviewMsg struct {
	p     *convPicker
	ref   index.Ref
	gen   uint64
	items []harness.Item
	err   error
}

// pickRemovedMsg is the answer of the delete of the result ref.
type pickRemovedMsg struct {
	p   *convPicker
	ref index.Ref
	err error
}

// previewable reports whether r has a preview: a conversation of devtools
// ai of this machine.
func previewable(r index.Result) bool {
	return !r.Remote && r.Ref.Source == index.SourceDevtools
}

// previewShown reports whether the picker, drawn w wide, has the pane.
func (p *convPicker) previewShown(w int) bool { return p.preview != nil && w >= previewMinW }

// stopPreview gives up the read of the preview on its way.
func (p *convPicker) stopPreview() {
	if p.pv.cancel != nil {
		p.pv.cancel()
		p.pv.cancel = nil
	}
	p.pv.loading = false
}

// follow is the command that reads the preview of the result highlighted
// now, when the picker shows the pane (as wide as it was drawn last) and
// it is not that result's already. A result without a preview, or none
// highlighted, leaves the pane saying so.
func (p *convPicker) follow() tea.Cmd {
	if !p.previewShown(p.w) {
		return nil
	}
	r, ok := p.chosen()
	switch {
	case !ok:
		if p.pv.ref != (index.Ref{}) {
			p.stopPreview()
			p.pv = pickPreview{}
		}
		return nil
	case r.Ref == p.pv.ref:
		return nil
	}
	p.stopPreview()
	p.pv = pickPreview{ref: r.Ref}
	if !previewable(r) {
		return nil
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.reads++
	p.pv.loading, p.pv.cancel, p.pv.gen = true, cancel, p.reads
	read, group, d, gen := p.preview, p.group, p.debounce, p.pv.gen
	return func() tea.Msg {
		msg := pickPreviewMsg{p: p, ref: r.Ref, gen: gen}
		sleep(ctx, min(d, previewDebounce))
		if msg.err = ctx.Err(); msg.err != nil {
			return msg
		}
		if !group.enter() {
			msg.err = context.Canceled
			return msg
		}
		defer group.leave()
		msg.items, msg.err = read(ctx, r)
		return msg
	}
}

// previewDone takes the answer of a read of a preview: only that of the
// result whose preview is on its way.
func (p *convPicker) previewDone(msg pickPreviewMsg) bool {
	if msg.ref != p.pv.ref || msg.gen != p.pv.gen || !p.pv.loading {
		return false
	}
	p.stopPreview()
	p.pv.items, p.pv.err = msg.items, msg.err
	return true
}

// askRemove is alt+x: the first on a result asks to be pressed again, the
// second deletes it, as the comment at the top says.
func (p *convPicker) askRemove() tea.Cmd {
	r, ok := p.chosen()
	if !ok {
		return nil
	}
	refuse := func(why string) tea.Cmd {
		p.removing, p.said = index.Ref{}, []string{why}
		return nil
	}
	switch {
	case p.remove == nil:
		return refuse(ui.AI("no-delete"))
	case r.Remote:
		return refuse(ui.AI("pick-delete-remote"))
	case r.Ref.Source != index.SourceDevtools:
		return refuse(ui.AI("pick-delete-foreign"))
	case r.Live:
		return refuse(ui.AI("pick-delete-live"))
	case p.removing != r.Ref:
		p.removing, p.said = r.Ref, []string{ui.AI("pick-delete-confirm", oneLine(r.Title))}
		return nil
	}
	p.removing, p.said = index.Ref{}, nil
	remove, ctx := p.remove, p.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, archiveWait)
		defer cancel()
		return pickRemovedMsg{p: p, ref: r.Ref, err: remove(ctx, r)}
	}
}

// removedDone takes the answer of a delete: the result leaves the list,
// the highlight on the one after it (the one before for the last), and
// the footer says what was done, or why not.
func (p *convPicker) removedDone(msg pickRemovedMsg) {
	if msg.err != nil {
		p.said = []string{ui.AI("not-deleted", msg.err.Error())}
		return
	}
	p.said = []string{ui.AI("pick-deleted")}
	if i := slices.IndexFunc(p.res.Items, func(r index.Result) bool { return r.Ref == msg.ref }); i >= 0 {
		p.res.Items = slices.Delete(p.res.Items, i, i+1)
		if p.sel > i || p.sel >= len(p.res.Items) {
			p.sel = max(p.sel-1, 0)
		}
	}
	if p.pv.ref == msg.ref {
		p.stopPreview()
		p.pv = pickPreview{}
	}
}

// previewElement builds the pane w wide and h high: the last messages of
// the highlighted conversation, the newest at the bottom, each under a
// label of who wrote it and cut to previewLines lines; or what it says in
// their place: that they load, why they could not be read, that there are
// none, or that the conversation has no preview.
func (p *convPicker) previewElement(w, h int, st *styles) *widget.Element {
	col := widget.Col()
	col.W, col.H = widget.Fixed(w), widget.Fill(1)
	col.Pad = widget.Insets{Left: 2}
	inner := max(w-2, 1)
	say := func(text string, style screen.Style) *widget.Element {
		ls := ui.Wrap(text, inner)
		for _, l := range ls[:min(len(ls), max(h, 1))] {
			col.Children = append(col.Children, line(widget.Label(l, style)))
		}
		return col
	}
	r, ok := p.chosen()
	switch {
	case !ok:
		return col
	case !previewable(r):
		return say(ui.AI("preview-none"), st.muted)
	case p.pv.ref != r.Ref || p.pv.loading:
		return say(ui.AI("preview-loading"), st.muted)
	case p.pv.err != nil:
		return say(ui.AI("preview-failed", p.pv.err.Error()), st.err)
	}
	var msgs []harness.Item
	for _, it := range p.pv.items {
		if (it.Type == harness.ItemUser || it.Type == harness.ItemAgent) && strings.TrimSpace(it.Text) != "" {
			msgs = append(msgs, it)
		}
	}
	if len(msgs) == 0 {
		return say(ui.AI("preview-empty"), st.muted)
	}
	msgs = msgs[max(len(msgs)-previewMessages, 0):]
	var lines []*widget.Element
	for _, it := range msgs {
		label, style := ui.AI("preview-you"), st.accent
		if it.Type == harness.ItemAgent {
			label, style = ui.AI("preview-agent"), st.comment
		}
		if len(lines) > 0 {
			lines = append(lines, line(widget.Label("", st.ink)))
		}
		lines = append(lines, line(widget.Label(label, style)))
		text := ui.Wrap(strings.Join(strings.Fields(oneLine(it.Text)), " "), inner)
		if len(text) > previewLines {
			text = append(text[:previewLines-1], ui.Truncate(text[previewLines-1]+" …", inner))
		}
		for _, l := range text {
			lines = append(lines, line(widget.Label(l, st.ink)))
		}
	}
	// The newest at the bottom: the lines that do not fit go from the top.
	col.Children = append(col.Children, lines[max(len(lines)-h, 0):]...)
	return col
}
