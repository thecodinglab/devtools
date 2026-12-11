package fleet

import (
	"fmt"
	"strings"
	"testing"

	"devtools/internal/hub"
	"devtools/internal/proto"
)

// hostOf is a record of a conversation outside devtools of the tests.
func hostOf(id, title, cwd string) proto.AIHost {
	return proto.AIHost{Conversation: id, Title: title, Cwd: cwd, Harness: proto.AIHarnessClaude, Status: proto.StatusWorking, Since: 1795000006000}
}

func TestABadHostRecordIsDropped(t *testing.T) {
	const good, other = "3d4a6f1c-8b2e-4c7a-9f10-2b5e6d7c8a90", "7c1e2d3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"
	f, mc := onlineMachine(t)
	snap := proto.Snapshot{
		Rev: 7,
		Hosts: []proto.AIHost{
			hostOf(good, "fix\x1b]52;c;aGk=\x07 it", "/home/me/dev"),
			hostOf("not-a-conversation", "x", "/home/me"),
			hostOf("3D4A6F1C-8B2E-4C7A-9F10-2B5E6D7C8A90", "capitals", "/home/me"),
			hostOf("3d4a6f1c-8b2e-1c7a-9f10-2b5e6d7c8a90", "a version 1 id", "/home/me"),
			hostOf(other, "relative", "dev/devtools"),
		},
	}
	f.replaceState(mc, snap)
	if len(mc.st.Hosts) != 2 {
		t.Fatalf("the hosts kept of a snapshot are %+v, want the two with a conversation's id", mc.st.Hosts)
	}
	if h := mc.st.Hosts[good]; strings.ContainsAny(h.Title, "\x1b\x07") || !strings.HasPrefix(h.Title, "fix") {
		t.Fatalf("the title was not cleaned: %q", h.Title)
	}
	if h := mc.st.Hosts[good]; h.Cwd != "/home/me/dev" || h.Status != proto.StatusWorking || h.Harness != proto.AIHarnessClaude {
		t.Fatalf("the good host became %+v", h)
	}
	if h := mc.st.Hosts[other]; h.Cwd != "" {
		t.Fatalf("a relative cwd was kept: %+v", h)
	}

	// A delta that puts a bad record drops it and keeps the good change
	// of the same delta; a delete removes a record.
	d := proto.Delta{Rev: 8, Changes: []proto.Change{
		proto.Put(hostOf("../../etc", "bad", "/home/me")),
		proto.Put(proto.AIHost{Conversation: good, Title: "next\x00", Cwd: "/home/me/dev", Harness: "x\x1b[2Jy", Status: proto.StatusBlocked}),
		proto.Del(proto.KindAIHost, other),
	}}
	if err := f.applyDelta(mc, d); err != nil {
		t.Fatal(err)
	}
	if _, ok := mc.st.Hosts["../../etc"]; ok || len(mc.st.Hosts) != 1 {
		t.Fatalf("the hosts after the delta are %+v, want only %s", mc.st.Hosts, good)
	}
	if h := mc.st.Hosts[good]; h.Status != proto.StatusBlocked || h.Title != "next" || h.Harness != proto.Unknown {
		t.Fatalf("the host put again became %+v", h)
	}

	// At most as many hosts as a server keeps.
	many := proto.Snapshot{Rev: 9}
	for n := range maxHosts + 5 {
		many.Hosts = append(many.Hosts, hostOf(fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n), "", "/"))
	}
	f.replaceState(mc, many)
	if len(mc.st.Hosts) != maxHosts {
		t.Fatalf("a snapshot of %d hosts kept %d, want %d", len(many.Hosts), len(mc.st.Hosts), maxHosts)
	}
	extra := hostOf(fmt.Sprintf("%08x-0000-4000-8000-%012x", 99999, 99999), "", "/")
	if err := f.applyDelta(mc, proto.Delta{Rev: 10, Changes: []proto.Change{proto.Put(extra)}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := mc.st.Hosts[extra.Conversation]; ok || len(mc.st.Hosts) != maxHosts {
		t.Fatalf("a delta grew the hosts beyond %d: %d", maxHosts, len(mc.st.Hosts))
	}
}

// cutNotes is the bounds the cut notes waiting in p name.
func cutNotes(p *hubQueue) []string {
	var out []string
	for _, e := range p.q {
		if e.ev.Kind == hub.Note && e.ev.Err.Reason == noteCut {
			out = append(out, e.ev.Err.Text)
		}
	}
	return out
}

// A list of hosts cut at its bound says that bound, 256, and not the 500
// of the sessions, which were not cut: from a snapshot and from a delta.
func TestACutOfTheHostsAloneNamesTheBoundOfTheHosts(t *testing.T) {
	f, mc := onlineMachine(t)
	p := stoppedQueue(nil)
	defer p.close()
	f.hub = p
	many := proto.Snapshot{Rev: 9}
	for n := range maxHosts + 1 {
		many.Hosts = append(many.Hosts, hostOf(fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n), "", "/"))
	}
	f.replaceState(mc, many)
	if got := cutNotes(p); len(got) != 1 || got[0] != "256" {
		t.Fatalf("a snapshot of %d hosts gave the cut notes %q, want one at 256", len(many.Hosts), got)
	}
	p.q = nil
	extra := hostOf(fmt.Sprintf("%08x-0000-4000-8000-%012x", 99999, 99999), "", "/")
	if err := f.applyDelta(mc, proto.Delta{Rev: 10, Changes: []proto.Change{proto.Put(extra)}}); err != nil {
		t.Fatal(err)
	}
	if got := cutNotes(p); len(got) != 1 || got[0] != "256" {
		t.Fatalf("a delta of one host too many gave the cut notes %q, want one at 256", got)
	}
}

func TestAnUntitledHostIsNamedByItsDirectoryWithoutItsControlCharacters(t *testing.T) {
	const id = "3d4a6f1c-8b2e-4c7a-9f10-2b5e6d7c8a90"
	const cwd = "/home/me/we\nb\x1b[2J‮notes\x7f"
	f, mc := onlineMachine(t)
	f.replaceState(mc, proto.Snapshot{Rev: 7, Hosts: []proto.AIHost{hostOf(id, "", cwd)}})
	items := agentItems(mc)
	if len(items) != 1 {
		t.Fatalf("the agents of the machine are %+v, want the host", items)
	}
	it := items[0]
	if it.Label != "web[2Jnotes" {
		t.Fatalf("the host is named %q, want its directory's base without control characters", it.Label)
	}
	// The path is the key of the row: it is kept as the record has it.
	if it.Path != cwd {
		t.Fatalf("the host's path became %q", it.Path)
	}
}
