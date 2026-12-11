package server

import (
	"sort"

	"devtools/internal/agent/resume"
	"devtools/internal/proto"
	"devtools/internal/server/model"
	"devtools/internal/session"
)

// ai.host (capability ai-hosts; proto/aihost.go): the status of a
// conversation of devtools ai that runs outside devtools, which its host
// tells the server itself because no pane's tracker sees it. A host in a
// pane is an agent of its pane; this is not the agent tracker and takes
// no part in it.
//
// The core keeps one record per conversation and the connection that
// registered it, its owner. Everything here runs on the loop. The records
// are not part of the model: they are never saved, are not carried across
// a live upgrade (which closes every connection, so every host registers
// again with the new image), and do not count for the server's
// keep-awake, since a host outside a pane holds its own lock.
//
// Who may register: a one-shot connection of this machine. A remote
// connection (one the bridge relays) is refused, because its host runs on
// another machine; an interactive connection is a window, never a host. A
// connection registers one conversation: a request for a second one is
// refused, a request for its own replaces the record. At most
// proto.MaxAIHosts records are kept; a further conversation is refused
// with CodeLimit, which bounds what the hosts of one user can make the
// server hold and send.
//
// A record lives as long as its owner: when the connection ends the
// record is deleted, unless another connection registered the same
// conversation meanwhile (a host that reconnected before the server saw
// the old connection end), which then owns it and keeps it. A connection
// whose record another one took is superseded and is refused every later
// ai.host: a report still in flight on the old connection, taken after
// the first one of the new, would otherwise take the record back, and the
// end of the old connection would then delete it while the new one,
// which reports only when something changes, stays connected.
//
// Every record encodes within proto.MaxAIHostRecord (Check, and again
// after the server's own sanitising), so the hosts of a snapshot never
// take more than MaxAIHosts times that, half of the wire's bound; the
// delta that carries changes of many of them is cut by flushCosmetic.
//
// Every put and delete is a cosmetic change (deltas.go): it waits for
// CosmeticDelay with the other cosmetic ones. A connection that does not
// claim ai-hosts never receives the kind: its snapshot carries no hosts
// and its deltas are sent without their changes of hosts (broadcast).

// aiHost is the record of one registered conversation and its owner.
type aiHost struct {
	rec   proto.AIHost
	owner *conn
}

// aiHost answers ai.host. Everything that can refuse it is checked before
// the record changes, so a refused request changes nothing.
func (c *core) aiHost(cn *conn, m proto.Msg) (any, *model.Error) {
	var q proto.AIHostReport
	if err := decode(m, &q); err != nil {
		return nil, err
	}
	switch {
	case cn.remote:
		return nil, invalid("ai.host is taken only from a program of this machine, not over a bridge")
	case cn.kind != proto.KindOneshot:
		return nil, invalid("ai.host is taken only on a one-shot connection")
	}
	if err := q.Check(); err != nil {
		return nil, invalid(err.Error())
	}
	if !(resume.AI{}).Valid(q.ID) {
		return nil, invalid("conversation " + session.Sanitize(q.ID, 64) + " is not the id of a conversation of devtools ai")
	}
	if cn.aiHost != "" && cn.aiHost != q.ID {
		return nil, invalid("this connection registered conversation " + cn.aiHost + " already; a connection registers one conversation")
	}
	if h, ok := c.hosts[q.ID]; cn.aiHost != "" && (!ok || h.owner != cn) {
		return nil, invalid("another connection registered conversation " + q.ID + " after this one; this connection reports it no more")
	}
	if _, ok := c.hosts[q.ID]; !ok && len(c.hosts) >= proto.MaxAIHosts {
		return nil, &model.Error{Code: proto.CodeLimit, Text: "the server keeps at most 256 conversations outside devtools"}
	}
	rec := q.Record()
	rec.Title = session.Sanitize(rec.Title, session.MaxTitle)
	rec.Harness = session.Sanitize(rec.Harness, proto.MaxAIHostHarness)
	if rec.Encoded() > proto.MaxAIHostRecord {
		return nil, invalid("the record of the conversation is longer than 8 KiB as JSON")
	}
	if c.hosts == nil {
		c.hosts = map[string]*aiHost{}
	}
	if cn.aiHost == "" {
		c.s.log.Info("ai host registered", "conn", cn.id, "conversation", q.ID, "pid", q.Pid)
	}
	cn.aiHost = q.ID
	c.hosts[q.ID] = &aiHost{rec: rec, owner: cn}
	c.publish([]proto.Change{proto.Put(rec)}, false)
	return nil, nil
}

// endAIHost deletes the record the connection owns, if it still owns one;
// called when the connection is dropped.
func (c *core) endAIHost(cn *conn) {
	if cn.aiHost == "" {
		return
	}
	h, ok := c.hosts[cn.aiHost]
	if !ok || h.owner != cn {
		return
	}
	delete(c.hosts, cn.aiHost)
	c.publish([]proto.Change{proto.Del(proto.KindAIHost, cn.aiHost)}, false)
}

// hostList is the records in the order of their conversations, for a
// snapshot.
func (c *core) hostList() []proto.AIHost {
	if len(c.hosts) == 0 {
		return nil
	}
	out := make([]proto.AIHost, 0, len(c.hosts))
	for _, h := range c.hosts {
		out = append(out, h.rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Conversation < out[j].Conversation })
	return out
}

// withoutHosts is changes without those of hosts, never nil, so that an
// emptied delta still encodes its changes as an empty list.
func withoutHosts(changes []proto.Change) []proto.Change {
	out := make([]proto.Change, 0, len(changes))
	for _, ch := range changes {
		if ch.Kind != proto.KindAIHost {
			out = append(out, ch)
		}
	}
	return out
}

// hasHosts reports whether any of changes is of a host.
func hasHosts(changes []proto.Change) bool {
	for _, ch := range changes {
		if ch.Kind == proto.KindAIHost {
			return true
		}
	}
	return false
}
