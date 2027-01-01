package server

import (
	"devtools/internal/handover"
	"devtools/internal/server/persist"
	"devtools/internal/vt"
)

// Fit to this screen (docs/mobile-plan.md, section 5). A phone watches a
// pane through a passive view (passive.go) and may take the session's size
// for a while with an ordinary view.set. It is no window the user works in
// from now on, so what it took is given back when its ordinary view ends,
// by a passive view.set, a view.clear, a view of another session or the end
// of the connection: to the window that displays the session, which owner
// finds by itself, and when there is none to the size and the colours the
// session had before, which are kept here.
//
// The server tells such a connection by the passive view.set it sent
// earlier (conn.visitor). A window never sends one, and for a session that
// only windows displayed nothing here applies: it keeps the size of the
// last of them, as it always did.

// before is what a session had when a visitor took its size.
type before struct {
	cols, rows int
	colors     vt.Colors
	colored    bool // the session had colours
}

// borrow notes, before the size and colours of o are given to the session,
// what it has now if o is a visitor that takes them from a window or from
// nobody. A window that owns the session ends the note: what it has is the
// session's own.
func (c *core) borrow(sid string, o *conn) {
	if !o.visitor {
		delete(c.lent, sid)
		return
	}
	if _, ok := c.lent[sid]; ok {
		return // from an earlier visitor, whose size is not the session's own
	}
	cols, rows, ok := c.model.Size(sid)
	if !ok {
		return
	}
	col, colored := c.colors[sid]
	c.lent[sid] = before{cols: cols, rows: rows, colors: col, colored: colored}
}

// giveBack gives every session whose visitors have all left, and that no
// window displays, what it had before. On the loop, after borrow ran for
// every session that is displayed.
func (c *core) giveBack() {
	for sid, b := range c.lent {
		if _, ok := c.known.Sessions[sid]; !ok {
			delete(c.lent, sid)
			continue
		}
		if c.owner(sid) != nil {
			continue
		}
		delete(c.lent, sid)
		c.apply(c.model.SetSize(sid, b.cols, b.rows), true)
		if b.colored && c.colors[sid] != b.colors {
			c.colors[sid] = b.colors
			c.paintSession(sid, b.colors)
		}
	}
}

// saved is the model as state.json keeps it, with the sessions' own sizes.
func (c *core) saved() persist.State {
	st := c.model.Save()
	for i := range st.Sessions {
		x := &st.Sessions[i]
		if b, ok := c.lent[x.ID]; ok {
			x.Cols, x.Rows = b.cols, b.rows
		}
	}
	return st
}

// ownSizes puts the sessions' own sizes and colours into the payload of a
// live upgrade, which ends every connection and with it every visit. The
// panes keep the size they run at in it; the new image resizes them
// (model.Settle).
func (c *core) ownSizes(h *handover.Header) {
	for i := range h.State.Sessions {
		x := &h.State.Sessions[i]
		if b, ok := c.lent[x.ID]; ok {
			x.Cols, x.Rows = b.cols, b.rows
			if b.colored {
				h.Colors[x.ID] = handover.Colors{Fg: b.colors.Fg, Bg: b.colors.Bg, Dark: b.colors.Dark}
			}
		}
	}
}
