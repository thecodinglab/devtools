package servertest_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/server"
	"devtools/internal/server/servertest"
	"devtools/internal/testkit"

	"github.com/charmbracelet/x/term"
)

func init() { testkit.RegisterHelper("aireports", helperAIReports) }

// aiReports are the OSC 7501 reports the helper aireports writes for the
// bytes it reads, as the view of devtools ai writes them.
var aiReports = map[byte]string{
	'w': "\x1b]7501;state=working\x1b\\",
	'b': "\x1b]7501;state=blocked:kind=question\x1b\\",
	'i': "\x1b]7501;state=idle\x1b\\",
}

// helperAIReports stands in for the host of devtools ai: in raw mode it
// prints "ready", then for every byte it reads that aiReports knows the
// report of it, until its input ends.
func helperAIReports(args []string) int {
	if st, err := term.MakeRaw(os.Stdin.Fd()); err == nil {
		defer term.Restore(os.Stdin.Fd(), st)
	}
	os.Stdout.WriteString("ready\r\n")
	buf := make([]byte, 64)
	for {
		n, err := os.Stdin.Read(buf)
		for _, c := range buf[:n] {
			if r, ok := aiReports[c]; ok {
				os.Stdout.WriteString(r)
			}
		}
		if err != nil {
			return 0
		}
	}
}

// agentsClient dials the server of socket as an interactive client that
// claims the agents, and so gets event.agent.
func agentsClient(t *testing.T, socket string) *prototest.Client {
	t.Helper()
	h := prototest.Interactive()
	h.Caps = append(h.Caps, proto.CapAgents)
	return prototest.Dial(t, socket, h)
}

func agentEventsOf(c *prototest.Client, from int) []proto.Msg {
	var out []proto.Msg
	for i, m := range c.Received() {
		if i >= from && m.T == proto.TypeEventAgent {
			out = append(out, m)
		}
	}
	return out
}

// A live upgrade of the real server while a pane's devtools ai waits for
// the user: after the new image adopted the panes, the pane is still an
// agent of the kind ai that needs the user since the same time, no
// event.agent rings again, and the host's next report is taken. The pane's
// program is the test binary run through a link named devtools, with the
// argument ai, so that the server's tracker sees devtools ai.
func TestALiveUpgradeKeepsAnAiPaneThatNeedsTheUser(t *testing.T) {
	dir := testkit.ShortTempDir(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(testkit.ShortTempDir(t), "devtools")
	if err := os.Symlink(self, bin); err != nil {
		t.Fatal(err)
	}
	socket := servertest.Start(t, dir, servertest.WithLiveUpgrade(), servertest.WithHelper("aireports"),
		servertest.WithOptions(func(o *server.Options) {
			o.Shell = []string{bin, "ai"}
			o.ProcInterval = 50 * time.Millisecond
		}))
	c := agentsClient(t, socket)
	v := c.View(proto.ViewSet{Dir: dir, Name: "work", Cols: 80, Rows: 24})
	p := v.Panes[0]
	c.WaitFor(p, "ready")
	c.WaitState("the pane runs devtools ai", func(st proto.State) bool { return st.Agents[p].Kind == proto.AgentAI })
	c.Type(p, "w")
	c.WaitState("devtools ai works", func(st proto.State) bool { return st.Agents[p].Status == proto.StatusWorking })
	c.Type(p, "b")
	before := c.WaitState("devtools ai needs the user", func(st proto.State) bool {
		return st.Agents[p].Status == proto.StatusBlocked
	}).Agents[p]
	c.WaitMessage(proto.TypeEventAgent, 0)

	res, r := upgradeNow(t, socket)
	if !r.OK {
		t.Fatalf("server.upgrade: %s %s", r.Code, r.Text)
	}
	if res.Panes != 1 {
		t.Fatalf("result %+v", res)
	}
	c.WaitClosed()
	testkit.Eventually(t, 10*time.Second, "the upgrade completed", func() bool { return servertest.Upgrades(socket) == 1 })

	d := agentsClient(t, socket)
	if got := d.State().Agents[p]; got != before {
		t.Fatalf("after the upgrade the agent is %+v, was %+v", got, before)
	}
	// The polls of the new image find the same host: it still needs the
	// user, its time did not move and no bell rings again.
	time.Sleep(500 * time.Millisecond) // ten polls
	if got := d.State().Agents[p]; got != before {
		t.Fatalf("after the new image's polls the agent is %+v, was %+v", got, before)
	}
	if r := d.Request(proto.StateGet{}); !r.OK {
		t.Fatalf("state.get: %s %s", r.Code, r.Text)
	}
	if evs := agentEventsOf(d, 0); len(evs) != 0 {
		t.Fatalf("after the upgrade event.agent %v", evs)
	}
	// Its next report is taken as before the upgrade.
	d.View(proto.ViewSet{Session: v.Session, Cols: 80, Rows: 24})
	d.Type(p, "w")
	d.WaitState("devtools ai works again", func(st proto.State) bool { return st.Agents[p].Status == proto.StatusWorking })
}
