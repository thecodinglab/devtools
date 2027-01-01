package server

import (
	"slices"

	"devtools/internal/agent"
	"devtools/internal/agent/resume"
	"devtools/internal/pane"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/server/persist"
	"devtools/internal/session"
)

// ai.open (capability ai-open; docs/mobile-plan.md, section 6): a pane that
// runs a conversation of devtools ai although nobody displays it, for a
// conversation started or continued from a phone. The pane is started as
// after a restart (resume.go): the login shell, direnv, then
//
//	devtools ai resume <id>
//
// and a shell again when that ends. So it needs what resuming needs, a
// server without a configured shell that knows where the hosts keep their
// run files (canOpenAI).
//
// The pane found or made is the conversation's from before anything starts
// until its host is seen in it: a reservation, by which a repeat finds the
// pane of the first request however long a shell's startup files take. From
// then on the pane's record says it (Core.SetResume), as for a conversation
// started at the desk. The record is written with the reservation too, so a
// stop in between brings the conversation back, and so the reservations of
// a server that upgraded itself are its panes' records (restoreReserved).
//
// The server cannot tell whether a conversation came up; ai.start asks the
// host itself. What it sees is the shell that takes over when the command
// ended (fellBack). Such a pane is used again by the next request, its
// program replaced, unless somebody typed into it, or may have before the
// server upgraded itself: then it is their shell, and the conversation gets
// a tab of its own.

// maxReserved bounds the conversations whose host was not seen yet: how many
// programs a caller can have the server start without one of them coming
// up.
const maxReserved = 64

// reservation is the pane a conversation is being started in.
type reservation struct {
	pane   string
	failed bool // its shell took over before the conversation was seen
}

// canOpenAI reports whether the server announces ai-open.
func (c *core) canOpenAI() bool {
	return len(c.s.o.Shell) == 0 && stateOf(c).aiState != ""
}

// aiOpen answers ai.open.
func (c *core) aiOpen(cn *conn, m proto.Msg) (any, *model.Error) {
	var q proto.AIOpen
	if err := decode(m, &q); err != nil {
		return nil, err
	}
	if err := q.Check(); err != nil {
		return nil, invalid(err.Error())
	}
	conv := q.Conversation
	if !(resume.AI{}).Valid(conv) {
		return nil, invalid("conversation " + session.Sanitize(conv, 64) + " is not the id of a conversation of devtools ai")
	}
	if !c.canOpenAI() {
		return nil, &model.Error{Code: proto.CodeUnsupported, Text: "the panes of this server run a configured shell, which starts no conversation"}
	}
	id, again := c.paneFor(conv)
	if id == "" {
		if len(c.reserved) >= maxReserved {
			return nil, &model.Error{Code: proto.CodeLimit, Text: "too many conversations are being started"}
		}
		var err *model.Error
		if id, err = c.addPaneFor(q); err != nil {
			return nil, err
		}
	}
	started, err := c.startConversation(id, conv, again)
	if err != nil {
		return nil, err
	}
	p := c.known.Panes[id]
	return proto.AIOpenResult{Pane: id, Tab: p.Tab, Session: p.Session, Started: started}, nil
}

// aiRecord is the record of a pane that brings the conversation back.
func aiRecord(conv string) persist.Resume {
	return persist.Resume{Kind: string(agent.AI), ID: conv}
}

// paneFor returns the pane that runs the conversation or will, "" for none:
// the one reserved for it, else the one whose record names it, a running
// one before one that is started for it now. again says that the pane runs
// the shell of an attempt that failed, which is to be replaced.
//
// A pane that only shows the conversation, as the view of a host elsewhere,
// is none: it would not run it.
func (c *core) paneFor(conv string) (id string, again bool) {
	if r, ok := c.reserved[conv]; ok {
		h := c.handles[r.pane]
		switch {
		case c.known.Panes[r.pane].State != proto.PaneRunning || h == nil:
			// It exited, or it went: looked for below.
		case !r.failed:
			return r.pane, false
		case !h.touched.Load():
			return r.pane, true
		}
		delete(c.reserved, conv)
	}
	want := aiRecord(conv)
	for _, x := range c.model.Snapshot().Panes {
		if r := c.model.Resume(x.ID); r == nil || *r != want {
			continue
		}
		if x.State == proto.PaneRunning {
			return x.ID, false
		}
		if id == "" {
			id = x.ID
		}
	}
	return id, false
}

// addPaneFor makes the pane of a conversation that has none: a tab at the
// end of the session of its directory, whose current tab stays, or the
// first pane of a session opened for it.
func (c *core) addPaneFor(q proto.AIOpen) (string, *model.Error) {
	sid, created, err := c.openSession(q.Cwd, q.Name)
	if err != nil {
		return "", err
	}
	if created {
		return c.known.Tabs[c.known.Sessions[sid].Current].Focused, nil
	}
	_, id, r, err := c.model.AddTab(sid, "")
	if err != nil {
		return "", err
	}
	c.apply(r, true)
	return id, nil
}

// startConversation reserves the pane for the conversation and starts it,
// unless it runs already.
func (c *core) startConversation(id, conv string, again bool) (started bool, _ *model.Error) {
	if c.known.Panes[id].State == proto.PaneRunning && !again {
		return false, nil
	}
	c.reserved[conv] = &reservation{pane: id}
	started, r, err := c.model.Start(id, aiRecord(conv), again)
	if err != nil {
		delete(c.reserved, conv)
		return false, err
	}
	c.apply(r, true)
	c.unsaved()
	if h := c.handles[id]; h != nil {
		h.touched.Store(false)
	}
	return started, nil
}

// restoreReserved reserves the panes of a model taken over from another
// image whose conversation was started and not seen yet.
func (c *core) restoreReserved() {
	for id, r := range c.model.Handed() {
		if r.Kind == string(agent.AI) && len(c.reserved) < maxReserved {
			c.reserved[r.ID] = &reservation{pane: id}
		}
	}
}

// endReserved ends the reservation of a pane: a conversation was seen in it,
// whose record names it from now on, or the pane went.
func (c *core) endReserved(id string) {
	for conv, r := range c.reserved {
		if r.pane == id {
			delete(c.reserved, conv)
		}
	}
}

// fellBack notes that the command of a reserved pane ended before its
// conversation was seen: the foreground group is the login shell that the
// pane's command ends with (resumeArgv). Its record goes with it, so a
// restart does not try the conversation again by itself.
func (c *core) fellBack(id string, info pane.Info, group []platform.Proc) {
	for conv, r := range c.reserved {
		if r.pane != id || r.failed {
			continue
		}
		i := slices.IndexFunc(group, func(p platform.Proc) bool { return p.Pid == info.Shell })
		if i < 0 {
			return
		}
		if args := group[i].Args; len(args) != 2 || args[1] != "-l" {
			return
		}
		r.failed = true
		c.s.log.Info("the conversation did not start; its pane is a shell", "pane", id, "conversation", conv)
		if c.model.DropHanded(id, aiRecord(conv)) {
			c.unsaved()
		}
		return
	}
}
