package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// hostReport is an ai.host of the conversation id in status.
func hostReport(id, status string) proto.AIHostReport {
	return proto.AIHostReport{ID: id, Title: "fix the flaky test", Cwd: "/home/me/dev", Harness: proto.AIHarnessClaude, Status: status, Since: 1795000006000, Pid: 4242}
}

// hostID is the n-th conversation id of these tests, a version 4 UUID.
func hostID(n int) string { return fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n) }

// oneshotWith dials a one-shot connection of this machine that claims caps.
func (ts *testServer) oneshotWith(caps ...string) *prototest.Client {
	ts.t.Helper()
	h := prototest.Oneshot("")
	h.Caps = caps
	return prototest.Dial(ts.t, ts.socket, h)
}

// hostsOnTheLoop is the conversations the core keeps, read on the loop.
func (ts *testServer) hostsOnTheLoop() map[string]proto.AIHost {
	ts.t.Helper()
	out := map[string]proto.AIHost{}
	ts.do(func(c *core) {
		for id, h := range c.hosts {
			out[id] = h.rec
		}
	})
	return out
}

// connsOnTheLoop is the number of connections of the registry.
func (ts *testServer) connsOnTheLoop() int {
	ts.t.Helper()
	n := 0
	ts.do(func(c *core) { n = len(c.reg.list()) })
	return n
}

func TestARegisteredHostShowsInTheSnapshotOfAClaimingConnectionOnly(t *testing.T) {
	ts := newTestServer(t)
	host := ts.oneshot()
	if !slices.Contains(host.Welcome().Caps, proto.CapAIHosts) {
		t.Fatalf("welcome.caps %v does not announce %s", host.Welcome().Caps, proto.CapAIHosts)
	}
	q := hostReport(aiConv, proto.StatusWorking)
	q.Title = "fix\x1b[31m it"
	ok(t, host, q)

	claiming := ts.interactiveWith(proto.CapAIHosts)
	got, have := claiming.State().Hosts[aiConv]
	want := proto.AIHost{Conversation: aiConv, Title: "fix[31m it", Cwd: "/home/me/dev", Harness: proto.AIHarnessClaude, Status: proto.StatusWorking, Since: 1795000006000}
	if !have || got != want {
		t.Fatalf("the snapshot of a claiming window has the host %+v (%t), want %+v", got, have, want)
	}
	if hosts := ts.stateGet(ts.oneshotWith(proto.CapAIHosts)).Hosts; len(hosts) != 1 || hosts[0] != want {
		t.Fatalf("state.get of a claiming command has the hosts %+v", hosts)
	}

	plain := ts.interactive()
	if hosts := plain.State().Hosts; len(hosts) != 0 {
		t.Fatalf("the snapshot of a window that does not claim %s has the hosts %+v", proto.CapAIHosts, hosts)
	}
	if hosts := ts.stateGet(ts.oneshot()).Hosts; hosts != nil {
		t.Fatalf("state.get of a command that does not claim %s has the hosts %+v", proto.CapAIHosts, hosts)
	}
	if hosts := ts.stateGet(plain).Hosts; hosts != nil {
		t.Fatalf("state.get of a window that does not claim %s has the hosts %+v", proto.CapAIHosts, hosts)
	}

	// A host is neither an agent, nor saved, nor a reason to keep the
	// machine awake.
	ts.do(func(c *core) {
		if len(c.known.Agents) != 0 || c.model.Working() {
			t.Errorf("a host became an agent: %+v, working %t", c.known.Agents, c.model.Working())
		}
		if c.saveDirty || c.saveArmed {
			t.Errorf("a host made the state unsaved")
		}
	})
}

func TestDeltasToAConnectionThatDoesNotClaimAiHostsCarryNoHostButKeepTheirRevisions(t *testing.T) {
	ts := newTestServer(t)
	claiming := ts.interactiveWith(proto.CapAIHosts)
	plain := ts.interactive()
	host := ts.oneshot()

	ok(t, host, hostReport(aiConv, proto.StatusWorking))
	st := claiming.WaitState("the host's record", func(s proto.State) bool { return s.Hosts[aiConv].Status == proto.StatusWorking })
	plain.WaitState("the revision of the host's delta", func(s proto.State) bool { return s.Rev >= st.Rev })

	// A change of the model after it: no gap on either connection.
	s, _, _ := ts.open(ts.oneshot())
	for _, c := range []*prototest.Client{claiming, plain} {
		c.WaitState("the new session", func(st proto.State) bool { _, ok := st.Sessions[s]; return ok })
		if err := c.Err(); err != nil {
			t.Fatalf("a connection failed: %v", err)
		}
	}
	ok(t, host, hostReport(aiConv, proto.StatusBlocked))
	claiming.WaitState("the host blocked", func(s proto.State) bool { return s.Hosts[aiConv].Status == proto.StatusBlocked })
	last := claiming.State().Rev
	plain.WaitState("the revision of the second delta of the host", func(s proto.State) bool { return s.Rev >= last })

	full, bare := deltasOf(t, claiming, 0), deltasOf(t, plain, 0)
	if len(full) != len(bare) {
		t.Fatalf("the claiming window got %d deltas, the other %d", len(full), len(bare))
	}
	emptied := 0
	for i := range full {
		if full[i].Rev != bare[i].Rev {
			t.Fatalf("delta %d has revision %d and %d", i, full[i].Rev, bare[i].Rev)
		}
		if hasHosts(bare[i].Changes) {
			t.Fatalf("a delta of the window that does not claim %s carries a host: %+v", proto.CapAIHosts, bare[i].Changes)
		}
		if !slices.EqualFunc(withoutHosts(full[i].Changes), bare[i].Changes, func(a, b proto.Change) bool {
			return a.Op == b.Op && a.Kind == b.Kind && a.ID == b.ID && string(a.Value) == string(b.Value)
		}) {
			t.Fatalf("delta %d lost more than its hosts: %+v against %+v", i, bare[i].Changes, full[i].Changes)
		}
		if hasHosts(full[i].Changes) && len(bare[i].Changes) == 0 {
			emptied++
		}
	}
	if emptied < 2 {
		t.Fatalf("the window that does not claim %s got %d emptied deltas, want one per delta of only the host", proto.CapAIHosts, emptied)
	}
	for _, m := range plain.Received() {
		if m.T == proto.TypeStateDelta && strings.Contains(string(m.Body), `"changes":null`) {
			t.Fatalf("an emptied delta encodes its changes as null: %s", m.Body)
		}
	}
	if plain.Err() != nil || plain.State().Rev != claiming.State().Rev {
		t.Fatalf("the revisions parted: %d and %d (%v)", plain.State().Rev, claiming.State().Rev, plain.Err())
	}
}

func TestAHostRecordIsDeletedWhenItsConnectionEnds(t *testing.T) {
	ts := newTestServer(t)
	claiming := ts.interactiveWith(proto.CapAIHosts)
	host := ts.oneshot()
	ok(t, host, hostReport(aiConv, proto.StatusIdle))
	claiming.WaitState("the host's record", func(s proto.State) bool { _, ok := s.Hosts[aiConv]; return ok })

	host.Close()
	claiming.WaitState("the record deleted", func(s proto.State) bool { _, ok := s.Hosts[aiConv]; return !ok })
	if hosts := ts.hostsOnTheLoop(); len(hosts) != 0 {
		t.Fatalf("the core still keeps %+v", hosts)
	}
	if hosts := ts.stateGet(ts.oneshotWith(proto.CapAIHosts)).Hosts; len(hosts) != 0 {
		t.Fatalf("state.get still has %+v", hosts)
	}
}

func TestAReRegistrationFromAnotherConnectionKeepsTheRecordWhenTheOldOneEnds(t *testing.T) {
	ts := newTestServer(t)
	claiming := ts.interactiveWith(proto.CapAIHosts)
	old := ts.oneshot()
	ok(t, old, hostReport(aiConv, proto.StatusIdle))
	again := ts.oneshot()
	ok(t, again, hostReport(aiConv, proto.StatusWorking))
	claiming.WaitState("the record of the new connection", func(s proto.State) bool { return s.Hosts[aiConv].Status == proto.StatusWorking })

	before := ts.connsOnTheLoop()
	old.Close()
	testkit.Eventually(t, 5*time.Second, "the old connection dropped", func() bool { return ts.connsOnTheLoop() == before-1 })
	if h, have := ts.hostsOnTheLoop()[aiConv]; !have || h.Status != proto.StatusWorking {
		t.Fatalf("the end of the old connection took the record of the new one: %+v, %t", h, have)
	}
	ts.sync(claiming)
	time.Sleep(3 * ts.s.o.CosmeticDelay) // a delete would be held this long
	if h, have := claiming.State().Hosts[aiConv]; !have || h.Status != proto.StatusWorking {
		t.Fatalf("the window lost the record: %+v, %t", h, have)
	}

	again.Close()
	claiming.WaitState("the record deleted with its owner", func(s proto.State) bool { _, ok := s.Hosts[aiConv]; return !ok })
}

func TestAiHostIsRefusedOnABridgedOrInteractiveConnectionBeyond256HostsAndForASecondConversation(t *testing.T) {
	ts := newTestServer(t)
	refused := func(c *prototest.Client, q proto.AIHostReport, code, what string) {
		t.Helper()
		r := c.Request(q)
		if r.OK || r.Code != code {
			t.Fatalf("%s: ai.host answered ok %t, %s (%s), want %s", what, r.OK, r.Code, r.Text, code)
		}
	}

	bridged := prototest.Oneshot("")
	bridged.Remote = true
	refused(prototest.Dial(t, ts.socket, bridged), hostReport(aiConv, proto.StatusIdle), proto.CodeInvalid, "a bridged connection")
	refused(ts.interactive(), hostReport(aiConv, proto.StatusIdle), proto.CodeInvalid, "an interactive connection")
	refused(ts.oneshot(), hostReport("not-a-conversation", proto.StatusIdle), proto.CodeInvalid, "an id that is no conversation")
	refused(ts.oneshot(), hostReport(aiConv, proto.StatusDone), proto.CodeInvalid, "a status of done")
	if hosts := ts.hostsOnTheLoop(); len(hosts) != 0 {
		t.Fatalf("a refused ai.host registered %+v", hosts)
	}

	// One connection, one conversation; its own again replaces the record.
	host := ts.oneshot()
	ok(t, host, hostReport(aiConv, proto.StatusIdle))
	refused(host, hostReport(hostID(1), proto.StatusIdle), proto.CodeInvalid, "a second conversation")
	ok(t, host, hostReport(aiConv, proto.StatusBlocked))
	if hosts := ts.hostsOnTheLoop(); len(hosts) != 1 || hosts[aiConv].Status != proto.StatusBlocked {
		t.Fatalf("the hosts after a second conversation are %+v", hosts)
	}

	// The core keeps at most 256 conversations; one more is refused, but a
	// conversation it keeps may still report.
	ts.do(func(c *core) {
		for n := 2; len(c.hosts) < proto.MaxAIHosts; n++ {
			c.hosts[hostID(n)] = &aiHost{rec: proto.AIHost{Conversation: hostID(n), Cwd: "/", Status: proto.StatusIdle}}
		}
	})
	refused(ts.oneshot(), hostReport(hostID(1), proto.StatusIdle), proto.CodeLimit, "a conversation beyond 256")
	ok(t, host, hostReport(aiConv, proto.StatusWorking))
	if hosts := ts.hostsOnTheLoop(); len(hosts) != proto.MaxAIHosts || hosts[aiConv].Status != proto.StatusWorking {
		t.Fatalf("%d hosts, %+v", len(hosts), hosts[aiConv])
	}
}

// A host that connected again while the server had not yet seen its old
// connection end: a report still in flight on the old connection, taken
// after the first one of the new, is refused and leaves the record with
// the new connection, so the end of the old one does not delete it.
func TestALateReportOfASupersededConnectionLeavesTheRecordWithItsNewOwner(t *testing.T) {
	ts := newTestServer(t)
	claiming := ts.interactiveWith(proto.CapAIHosts)
	old := ts.oneshot()
	ok(t, old, hostReport(aiConv, proto.StatusIdle))
	again := ts.oneshot()
	ok(t, again, hostReport(aiConv, proto.StatusWorking))

	if r := old.Request(hostReport(aiConv, proto.StatusBlocked)); r.OK || r.Code != proto.CodeInvalid {
		t.Fatalf("a late report of the superseded connection answered ok %t, %s (%s), want %s", r.OK, r.Code, r.Text, proto.CodeInvalid)
	}
	if h := ts.hostsOnTheLoop()[aiConv]; h.Status != proto.StatusWorking {
		t.Fatalf("the late report changed the record to %+v", h)
	}

	before := ts.connsOnTheLoop()
	old.Close()
	testkit.Eventually(t, 5*time.Second, "the old connection dropped", func() bool { return ts.connsOnTheLoop() == before-1 })
	if h, have := ts.hostsOnTheLoop()[aiConv]; !have || h.Status != proto.StatusWorking {
		t.Fatalf("the end of the superseded connection took the record of the new one: %+v, %t", h, have)
	}
	ok(t, again, hostReport(aiConv, proto.StatusBlocked))
	claiming.WaitState("the new owner's report", func(s proto.State) bool { return s.Hosts[aiConv].Status == proto.StatusBlocked })
	again.Close()
	claiming.WaitState("the record deleted with its owner", func(s proto.State) bool { _, ok := s.Hosts[aiConv]; return !ok })
}

// largestHost is the report of conv with the longest encoding ai.host
// takes: a title, harness and cwd of characters JSON escapes six times
// over, the cwd as long as Check lets it be.
func largestHost(t *testing.T, conv string) proto.AIHostReport {
	t.Helper()
	q := proto.AIHostReport{ID: conv, Title: strings.Repeat("<", proto.MaxAIHostTitle), Harness: strings.Repeat("&", proto.MaxAIHostHarness), Status: proto.StatusWorking, Since: 1795000006000}
	for n := proto.MaxAIPath - 1; n > 0; n-- {
		q.Cwd = "/" + strings.Repeat("&", n)
		if q.Check() == nil {
			return q
		}
	}
	t.Fatal("no cwd of ampersands passes Check")
	return q
}

// The most and the largest records the server takes still fit the wire:
// a window connected before them gets them in its deltas, a window that
// connects after them in its snapshot, and state.get answers with them;
// the cosmetic delta that carries them all is cut into several, each
// within maxCosmeticDelta.
func TestTheLargestHostStateTheServerTakesCanStillBeSent(t *testing.T) {
	ts := newTestServer(t)
	before := ts.interactiveWith(proto.CapAIHosts)
	plain := ts.interactive()
	from := len(before.Received())

	q := largestHost(t, aiConv)
	host := ts.oneshot()
	ok(t, host, q)
	if len(q.Cwd) < proto.MaxAIPath {
		longer := q
		longer.ID, longer.Cwd = hostID(1), q.Cwd+"&"
		if r := ts.oneshot().Request(longer); r.OK || r.Code != proto.CodeInvalid {
			t.Fatalf("a record longer than %d bytes encoded answered ok %t, %s (%s)", proto.MaxAIHostRecord, r.OK, r.Code, r.Text)
		}
	}
	rec := ts.hostsOnTheLoop()[aiConv]
	ts.do(func(c *core) {
		for n := 2; len(c.hosts) < proto.MaxAIHosts; n++ {
			r := rec
			r.Conversation = hostID(n)
			c.hosts[r.Conversation] = &aiHost{rec: r}
			c.publish([]proto.Change{proto.Put(r)}, false)
		}
	})

	full := func(s proto.State) bool { return len(s.Hosts) == proto.MaxAIHosts }
	before.WaitState("every host in the deltas", full)
	if !full(ts.interactiveWith(proto.CapAIHosts).State()) {
		t.Fatal("the snapshot of a window that connected after the hosts lacks some")
	}
	if hosts := ts.stateGet(ts.oneshotWith(proto.CapAIHosts)).Hosts; len(hosts) != proto.MaxAIHosts {
		t.Fatalf("state.get has %d hosts", len(hosts))
	}
	last := before.State().Rev
	plain.WaitState("the revisions of the hosts' deltas", func(s proto.State) bool { return s.Rev >= last })
	for _, c := range []*prototest.Client{before, plain} {
		if err := c.Err(); err != nil {
			t.Fatalf("a window failed: %v", err)
		}
	}
	n := 0
	for _, m := range before.Received()[from:] {
		if m.T != proto.TypeStateDelta {
			continue
		}
		n++
		if len(m.Body) > maxCosmeticDelta+1024 {
			t.Fatalf("a delta of %d bytes, above the bound of %d", len(m.Body), maxCosmeticDelta)
		}
	}
	if n < 2 {
		t.Fatalf("the hosts came in %d deltas, want them cut into several", n)
	}
}
