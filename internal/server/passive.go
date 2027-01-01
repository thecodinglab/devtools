package server

import (
	"slices"

	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/session"
)

// The passive view (capability view-passive; docs/mobile-plan.md, section
// 5; docs/mobile-protocol.md, section 5): a view.set with Passive shows one
// pane on its connection and changes nothing for anybody else.
//
// A connection with a passive view has conn.passive set and conn.view "",
// so everything that asks which connections display a session passes it by
// without knowing of it: the owner of the size and the colours (owner), the
// focus reports and what the user has seen (watching), the shown of
// event.agent and the routing of ui.hub and ui.switch (Conn.View). What is
// left are the places that follow the displayed set, which is the one pane
// here and not the current tab of a session (displayed, stale, show), and
// these exceptions:
//
//   - whether programs may draw images leaves its viewer out (answering)
//   - its keys, pastes and mouse reach the pane and count as no
//     interaction, neither for the size nor for the ssh agent, nor as
//     somebody at this machine (deskInput); only the automatic upgrade
//     waits for a pause in them (lastKeys)
//   - Enter on an exited pane does not start it again, and a pane that
//     never ran is no-pane rather than started
//   - it gets the clipboard of its pane only when it asked for it
//   - input.focus, view.colors and view.resize are ignored
//
// Its frames come at the size the pane has. An ordinary view.set on such a
// connection is a view like any other but for the size it takes, which is
// given back when it ends (fit.go).

// passiveView is the pane a connection displays passively.
type passiveView struct {
	session, pane string
	clipboard     bool // the client asked for the clipboard of the pane
}

// passiveSet is view.set with Passive. A request that is refused leaves the
// view the connection has.
func (c *core) passiveSet(cn *conn, id uint64, q proto.ViewSet) {
	if err := c.passiveTarget(q); err != nil {
		c.Fail(cn, id, err.Code, err.Text)
		return
	}
	c.leave(cn)
	cn.view = ""
	cn.passive = &passiveView{session: q.Session, pane: q.Pane, clipboard: q.Clipboard}
	cn.visitor = true
	ok := proto.Request(id, proto.ViewOK{
		Session: q.Session, Dir: c.known.Sessions[q.Session].Dir,
		Tab: c.known.Panes[q.Pane].Tab, Panes: []string{q.Pane},
	})
	c.show(cn, &ok)
}

// passiveTarget checks what a passive view.set names: a session, and a pane
// of it that runs or has run.
func (c *core) passiveTarget(q proto.ViewSet) *model.Error {
	if q.Session == "" || q.Pane == "" || q.Dir != "" || q.Name != "" {
		return invalid("a passive view.set names a session and a pane, and no dir")
	}
	if _, ok := c.known.Sessions[q.Session]; !ok {
		return &model.Error{Code: proto.CodeNoSession, Text: "session " + session.Sanitize(q.Session, 32) + " does not exist"}
	}
	p, ok := c.known.Panes[q.Pane]
	if !ok || p.Session != q.Session || (q.Tab != "" && p.Tab != q.Tab) {
		return &model.Error{Code: proto.CodeNoPane, Text: "pane " + session.Sanitize(q.Pane, 32) + " does not exist in that session"}
	}
	if c.handles[q.Pane] == nil {
		return &model.Error{Code: proto.CodeNoPane, Text: "pane " + session.Sanitize(q.Pane, 32) + " has not been started; nothing is shown of it"}
	}
	return nil
}

// displayedOn returns what the lane of cn is to show: the tab and the
// handles of its panes, nil for a pane without one. That is the current tab
// of the session of an ordinary view, and the one pane of a passive one,
// also while its tab is not the current one; nothing once that pane went.
func (c *core) displayedOn(cn *conn) (string, map[string]*handle) {
	v := cn.passive
	if v == nil {
		return c.displayed(cn.view)
	}
	p, ok := c.known.Panes[v.pane]
	h := c.handles[v.pane]
	if !ok || h == nil {
		return "", nil
	}
	return p.Tab, map[string]*handle{v.pane: h}
}

// displays reports whether cn has a view, of either kind.
func (cn *conn) displays() bool { return cn.view != "" || cn.passive != nil }

// getsClipboard reports whether cn is sent the clipboard of the pane p: an
// ordinary view that displays its tab, or a passive one of it that asked.
func (c *core) getsClipboard(cn *conn, p proto.Pane) bool {
	if cn.kind != proto.KindInteractive || cn.pending {
		return false
	}
	if v := cn.passive; v != nil {
		return v.clipboard && v.pane == p.ID
	}
	return cn.view == p.Session && c.known.Sessions[cn.view].Current == p.Tab
}

// activeViewers is vs without the passive ones.
func activeViewers(vs []*conn) []*conn {
	return slices.DeleteFunc(vs, func(cn *conn) bool { return cn.passive != nil })
}
