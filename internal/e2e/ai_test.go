package e2e

// The scenarios of devtools ai (section 8 of docs/ai-plan.md, Tests): the
// real command, its host and its view, against the fake harnesses of
// internal/ai/aitest. A fake plays one of the paced scenarios of
// testdata/ai, built from the drivers' recorded transcripts: it writes the
// harness's lines and holds the client to what the driver must write, word
// for word, so a scenario that ran to its end is a conversation the driver
// conducted correctly. Every failure of a fake is appended to its log,
// which the test reads at its end.
//
// Inside a devtools pane: the view streams, the server sees the pane as an
// agent of the kind ai (working, needs you, idle), a resize reflows, a
// bracketed paste reaches the composer, a click opens a card, an image is
// drawn in half blocks, and a cold restart of the server brings the pane
// back with devtools ai resume.
// Outside devtools, in a plain terminal: a chat with the fake Codex, a
// question answered, an interrupt, a resize while streaming, the command
// palette, an image attached and drawn with kitty graphics or in half
// blocks, and quitting ends the harness; a terminal closed mid-turn leaves the conversation
// running headless, and devtools ai resume in a new terminal attaches to
// it. Outside devtools with a server running on the machine, the server
// lists the conversation among its agents (devtools agents --json) while
// it runs, and no more once it has ended. Nothing here depends on the
// platform: the lifecycle checks run the same on Linux.
//
// Every expected text comes from internal/ui or from the scenario files.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/graphics"
	"devtools/internal/platform"
	"devtools/internal/proto"
	"devtools/internal/ui"
)

// recordedCwd is the working directory the Codex scenarios were written
// with; thread/start carries it, so it is replaced by the directory the
// conversation really runs in.
const recordedCwd = "/tmp/p0cx.w1"

// recordedDevtools is the devtools binary the Codex scenarios were written
// with: thread/start carries it as the command of the devtools MCP server,
// so it is replaced by m's, which the host runs as and injects
// (os.Executable).
const recordedDevtools = "/tmp/p0cx.bin/devtools"

// aiFake makes m's harness of name the fake that plays the scenario
// testdata/ai/<scenario>, with recordedCwd replaced by cwd and
// recordedDevtools by m's devtools: it links the
// fake into m's bin directory, writes the scenario among m's files and
// names it, and the fakes' log, in every environment of m from now on.
// The server takes its environment when it starts, and its panes theirs
// from it, so a scenario for a pane is set before m.Start. It returns the
// path of the scenario file, which a test may write again for the next
// start of the harness. The test fails at its end on anything in the log,
// which the fakes of both harnesses share.
func aiFake(t *testing.T, m *Machine, name harness.Name, scenario, cwd string) string {
	t.Helper()
	return aiFakeRunBy(t, m, name, scenario, cwd, m.Bin(devtools))
}

// aiChildFake is aiFake for the harness of a spawned conversation: its host
// runs as the file of its parent's running image (spawn.Headless), not as
// the link m.Bin(devtools) a command starts, and injects that file as the
// command of the devtools MCP server.
func aiChildFake(t *testing.T, m *Machine, name harness.Name, scenario, cwd string) string {
	t.Helper()
	return aiFakeRunBy(t, m, name, scenario, cwd, realDir(t, m.Bin(devtools)))
}

// aiFakeRunBy is aiFake for a harness whose host runs as the devtools at
// exe.
func aiFakeRunBy(t *testing.T, m *Machine, name harness.Name, scenario, cwd, exe string) string {
	t.Helper()
	path := m.fakeDir("ai-" + scenario)
	writeScenario(t, path, scenario, cwd, exe)
	log := m.fakeDir("ai-fakes.log")
	// The fakes of one machine share the log, which is checked once.
	checked := valueOf(m.Env(), aitest.LogVar) == log
	m.link(string(name), self())
	// A pane's environment is an allow-list (internal/pane); the
	// variables of the fakes reach the panes as the user's own would, by
	// DEVTOOLS_PASS_ENV, which names the variables of both fakes, so that
	// a test with both, a parent and the child it spawns, passes both.
	m.AddEnv(aitest.TranscriptVar(name)+"="+path, aitest.LogVar+"="+log,
		"DEVTOOLS_PASS_ENV="+aitest.TranscriptVar(harness.Claude)+","+aitest.TranscriptVar(harness.Codex)+","+aitest.LogVar)
	if !checked {
		t.Cleanup(func() {
			if l := aitest.FakeLog(t, log); l != "" {
				t.Errorf("a fake failed:\n%s", l)
			}
		})
	}
	return path
}

// writeScenario writes the scenario testdata/ai/<scenario> to path, for
// the next start of the fake harness, with recordedCwd replaced by cwd,
// recordedDevtools by exe, and each further pair of more (old, new) of the
// placeholders the scenario names, such as the id of a conversation the
// test has started meanwhile. A fake reads its scenario once, when it
// starts, so a harness that runs already plays on what it read.
func writeScenario(t *testing.T, path, scenario, cwd, exe string, more ...string) {
	t.Helper()
	if len(more)%2 != 0 {
		t.Fatalf("the replacements %q are not pairs", more)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "ai", scenario))
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte(recordedDevtools), []byte(exe))
	raw = bytes.ReplaceAll(raw, []byte(recordedCwd), []byte(cwd))
	for i := 0; i < len(more); i += 2 {
		if !bytes.Contains(raw, []byte(more[i])) {
			t.Fatalf("the scenario %s does not name %q", scenario, more[i])
		}
		raw = bytes.ReplaceAll(raw, []byte(more[i]), []byte(more[i+1]))
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// setScenario writes the scenario testdata/ai/<scenario> to path, for the
// next start of the fake harness.
func setScenario(t *testing.T, path, scenario string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "ai", scenario))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// realDir is dir with its symlinks resolved: the directory a process
// started in dir finds with getcwd (/tmp is /private/tmp on macOS).
func realDir(t *testing.T, dir string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// aiRun is what the run file of a host says, read as the server's resumer
// reads it: <state>/ai/run/<pid>.json of the host's pid. HostStart and
// HarnessStart are platform.StartTime of the host and of its harness, 0
// when the host could not read them (store.RunFile).
type aiRun struct {
	ID           string `json:"id"`
	HostStart    int64  `json:"host_start"`
	HarnessPid   int    `json:"harness_pid"`
	HarnessStart int64  `json:"harness_start"`
}

// maxRunFile bounds the read of a run file, as the host's own reader does.
const maxRunFile = 64 << 10

// runFile waits until the host with pid has written its run file with a
// harness, and returns it.
func runFile(t *testing.T, m *Machine, pid int) aiRun {
	t.Helper()
	path := filepath.Join(m.StateDir, "ai", "run", strconv.Itoa(pid)+".json")
	var rf aiRun
	eventually(t, 15*time.Second, "the run file of the host "+strconv.Itoa(pid), func() bool {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxRunFile))
		if err != nil {
			return false
		}
		rf = aiRun{}
		return json.Unmarshal(b, &rf) == nil && rf.ID != "" && rf.HarnessPid > 0
	})
	return rf
}

// gone reports whether no process has the pid any more.
func gone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// send types a message into the composer of the view and sends it.
func send(t *testing.T, x *Term, text string) {
	t.Helper()
	x.Type(text)
	waitText(t, x, 10*time.Second, text)
	x.Key("enter")
}

// viewStatus is what the status bar of the view says of the
// conversation's status: its glyph and its word.
func viewStatus(status string) string {
	g := ui.GlyphIdle
	switch status {
	case proto.StatusWorking:
		g = ui.GlyphWorking
	case proto.StatusBlocked:
		g = ui.GlyphBlocked
	}
	return glyph(g) + " " + ui.AgentWord(status)
}

// cardGuardWait outlasts the guard of a card of the view (cardGuard in
// internal/ai/tui, 400 ms): an enter or a space typed that soon after a
// card that came while the composer was typed into answers nothing.
const cardGuardWait = 600 * time.Millisecond

// The texts of the scenarios that the view shows.
const (
	codexHello  = "Hello from the fake Codex. Ask me anything."
	codexAnswer = "Spaces it is."
)

func TestAiOutsideDevtoolsChatsAsksAndInterrupts(t *testing.T) {
	m := newMachine(t, "desktop")
	aiFake(t, m, harness.Codex, "codex-chat.ndjson", realDir(t, m.Home))
	x := Attach(t, m, plain(m, 100, 30), "ai", "--harness", "codex", "--model", "gpt-6-luna")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	rf := runFile(t, m, x.Pid())

	// A chat.
	send(t, x, "Say hello.")
	waitText(t, x, 15*time.Second, codexHello)

	// A question, answered with the second option.
	send(t, x, "Ask me: tabs or spaces?")
	waitText(t, x, 15*time.Second, "Tabs or spaces?")
	// The card came within a second of the message typed for it, so for
	// cardGuard (400 ms, internal/ai/tui) an enter answers nothing: it
	// may have been typed for the composer. The answer waits it out, as a
	// person who reads the card does.
	time.Sleep(cardGuardWait)
	x.Key("down")
	x.Key("enter")
	waitText(t, x, 15*time.Second, codexAnswer)

	// A turn interrupted while it streams: ctrl+c interrupts, esc never
	// does.
	send(t, x, "Count to twenty, slowly.")
	waitText(t, x, 15*time.Second, "five, six,")
	// The fake Codex holds the turn open until it is interrupted, and
	// takes one interrupt: esc takes the composer to normal mode, and the
	// turn goes on.
	x.Key("esc")
	waitText(t, x, 5*time.Second, ui.AI("mode", "normal"))
	time.Sleep(500 * time.Millisecond)
	if all := strings.Join(x.Screen(), "\n"); strings.Contains(all, ui.AI("interrupted-turn")) || !strings.Contains(all, "five, six,") {
		t.Fatalf("esc interrupted the turn:\n%s", all)
	}
	x.Key("ctrl+c")
	waitText(t, x, 15*time.Second, ui.AI("interrupted-turn"))
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))

	// Quitting ends the host and its harness: ctrl+d quits from insert
	// mode (in normal mode it scrolls).
	x.Type("i")
	waitText(t, x, 5*time.Second, ui.AI("mode", "insert"))
	x.Key("ctrl+d")
	code, out := x.Exit()
	if code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	if !strings.Contains(lines(out), ui.AI("resume-hint", rf.ID)) {
		t.Fatalf("devtools ai did not say how to resume %s:\n%s", rf.ID, out)
	}
	eventually(t, 5*time.Second, "the fake Codex has ended", func() bool { return gone(rf.HarnessPid) })
	if _, err := os.Stat(filepath.Join(m.StateDir, "ai", "run", strconv.Itoa(x.Pid())+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the run file of the host is left: %v", err)
	}
}

func TestAiOutsideDevtoolsOpensThePaletteAndResumesFromIt(t *testing.T) {
	m := newMachine(t, "desktop")
	aiFake(t, m, harness.Claude, "claude-text.ndjson", realDir(t, m.Home))
	x := Attach(t, m, plain(m, 100, 30), "ai")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))

	// A / opens the palette: the view's commands, then those the fake
	// Claude Code reported in its answer to initialize.
	x.Type("/")
	waitText(t, x, 10*time.Second, ui.AI("palette-resume"))
	waitUntil(t, x, 5*time.Second, "the view's and the harness's commands", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("palette-resume")) && strings.Contains(all, ui.AI("palette-harness")) &&
			strings.Contains(all, "/clear") && strings.Contains(all, "Start a new session with empty context")
	})

	// Enter on /resume opens the conversation picker, as typing it does.
	x.Type("resume")
	waitUntil(t, x, 5*time.Second, "the palette filtered to /resume", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, ui.AI("palette-resume")) && !strings.Contains(all, "/clear")
	})
	x.Key("enter")
	waitText(t, x, 10*time.Second, ui.AI("resume-title"))
	x.Key("escape")
	waitUntil(t, x, 10*time.Second, "the picker closed", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return !strings.Contains(all, ui.AI("resume-title")) && strings.Contains(all, ui.AI("placeholder"))
	})

	// The scenario's turn, so that the fake ends as it expects.
	send(t, x, "Remember the word heron.")
	waitText(t, x, 15*time.Second, "I will remember the word heron.")
	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
}

// placeImage writes the image of the scenario claude-image into dir and
// returns its path.
func placeImage(t *testing.T, dir string) string {
	t.Helper()
	png, err := os.ReadFile(filepath.Join("testdata", "ai", "sunset.png"))
	if err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(dir, "sunset.png")
	if err := os.WriteFile(img, png, 0o600); err != nil {
		t.Fatal(err)
	}
	return img
}

// sendImage pastes the path of img into the composer, where it becomes a
// chip, and sends it with the text of claude-image; the fake's answer
// comes back.
func sendImage(t *testing.T, x *Term, img string) {
	t.Helper()
	x.Type("\x1b[200~" + img + "\x1b[201~")
	waitText(t, x, 10*time.Second, ui.AI("image-chip", filepath.Base(img)))
	send(t, x, " Describe the image.")
	waitText(t, x, 15*time.Second, "I will remember the word heron.")
}

// countOnScreen counts s in the rows.
func countOnScreen(rows []string, s string) int {
	n := 0
	for _, r := range rows {
		n += strings.Count(r, s)
	}
	return n
}

// The placeholder of kitty graphics, and the upper half block.
const (
	kittyPlaceholder = "\U0010EEEE"
	upperHalfBlock   = "\u2580"
)

func TestAiOutsideDevtoolsDrawsAnImageWithKittyGraphicsOrInHalfBlocks(t *testing.T) {
	// The ghostty engine answers the kitty graphics query before DA1, as
	// Ghostty does: in 24-bit colour the image is kitty placeholders and
	// its transmit; with 256 colours the ids would not survive, and it is
	// half blocks.
	for _, c := range []struct {
		name  string
		env   []string
		kitty bool
	}{
		{"truecolor", []string{"TERM=xterm-256color", "COLORTERM=truecolor"}, true},
		{"256 colours", []string{"TERM=xterm-256color"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t, "desktop")
			aiFake(t, m, harness.Claude, "claude-image.ndjson", realDir(t, m.Home))
			img := placeImage(t, realDir(t, m.Home))
			o := plain(m, 100, 30)
			o.Env = append(o.Env, c.env...)
			x := Attach(t, m, o, "ai")
			waitText(t, x, 15*time.Second, ui.AI("placeholder"))
			sendImage(t, x, img)
			want := upperHalfBlock
			if c.kitty {
				want = kittyPlaceholder
			}
			waitUntil(t, x, 10*time.Second, "the image", func(rows []string) bool { return countOnScreen(rows, want) > 20 })
			output := func() string {
				x.mu.Lock()
				defer x.mu.Unlock()
				return x.raw.String()
			}
			if c.kitty {
				// The transmit follows the frame that drew the cells.
				eventually(t, 5*time.Second, "the transmit of the image", func() bool { return strings.Contains(output(), "a=T") })
			}
			raw := output()
			if !strings.Contains(raw, "\x1b_G") || !strings.Contains(raw, "a=q") {
				t.Fatal("the view did not ask the terminal about kitty graphics")
			}
			alt, tr := strings.Index(raw, "\x1b[?1049h"), strings.Index(raw, "a=T")
			switch {
			case c.kitty && (tr < 0 || tr < alt):
				t.Fatalf("the transmit (at %d) is not after the switch to the alternate screen (at %d)", tr, alt)
			case !c.kitty && (tr >= 0 || strings.Contains(raw, kittyPlaceholder)):
				t.Fatal("the view sent kitty graphics to a terminal of 256 colours")
			}
			x.Key("ctrl+d")
			if code, out := x.Exit(); code != 0 {
				t.Fatalf("devtools ai exited %d:\n%s", code, out)
			}
		})
	}
}

// foxText is the answer of the streaming scenarios (claude-stream and
// codex-stream): 30 words, a pause of 2.5 s, and the rest.
const foxText = "The quick brown fox jumps over the lazy dog while the slow grey cat " +
	"watches from the warm windowsill, counting every leap and landing. " +
	"Each time the fox lands it shakes the dust from its tail, looks back " +
	"at the cat, and runs another lap around the old stone well in the " +
	"middle of the yard. By the tenth lap the dog is still asleep, the cat " +
	"has closed its eyes, and only the sparrows on the fence keep score."

// foxBeforePause is the end of what the scenarios stream before their
// pause: the 26th to the 30th word.
func foxBeforePause() []string { return strings.Fields(foxText)[25:30] }

// reflowed checks that rows show the whole of foxText, wrapped to the
// width of the screen and nothing else in between: its words in order,
// once, each row of it no wider than cols, with nothing left over from
// the layout at the width before (a repeated or cut word, a stray cell).
func reflowed(t *testing.T, x *Term, cols int) {
	t.Helper()
	want := strings.Fields(foxText)
	rows := x.Screen()
	var got []string
	first, last := -1, -1
	for i, r := range rows {
		if strings.Contains(r, want[0]+" "+want[1]+" "+want[2]) {
			if first >= 0 {
				t.Fatalf("the answer starts twice, at rows %d and %d; screen:\n%s", first, i, x.Golden().Plain())
			}
			first = i
		}
	}
	if first < 0 {
		t.Fatalf("the answer is not on screen:\n%s", x.Golden().Plain())
	}
	for i := first; i < len(rows) && len(got) < len(want); i++ {
		if n := len([]rune(rows[i])); n > cols {
			t.Fatalf("row %d is %d cells wide on a screen of %d", i, n, cols)
		}
		f := strings.Fields(rows[i])
		if i == first {
			f = f[max(slices.Index(f, want[0]), 0):]
		}
		got = append(got, f...)
		last = i
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("rows %d to %d hold\n%q\nwant\n%q\nscreen:\n%s", first, last, strings.Join(got, " "), foxText, x.Golden().Plain())
	}
	if last-first+1 < len([]rune(foxText))/cols {
		t.Fatalf("the answer takes %d rows at %d columns: it is not wrapped to the screen", last-first+1, cols)
	}
}

func TestAiOutsideDevtoolsReflowsOnAResizeWhileStreaming(t *testing.T) {
	m := newMachine(t, "desktop")
	aiFake(t, m, harness.Codex, "codex-stream.ndjson", realDir(t, m.Home))
	x := Attach(t, m, plain(m, 100, 30), "ai", "--harness", "codex", "--model", "gpt-6-luna")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	send(t, x, "Tell me about the fox.")

	// The pause after the thirtieth word: the turn is still streaming.
	waitText(t, x, 15*time.Second, strings.Join(foxBeforePause(), " "))
	waitText(t, x, 5*time.Second, viewStatus(proto.StatusWorking))
	if strings.Contains(strings.Join(x.Screen(), "\n"), "keep score.") {
		t.Fatal("the answer was complete before the resize")
	}
	x.Resize(60, 30)
	waitText(t, x, 15*time.Second, "keep score.")
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
	reflowed(t, x, 60)

	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
}

// The prompt and the answer of claude-ask.ndjson.
const (
	askPrompt   = "Use the AskUserQuestion tool to ask me one question: which colour I prefer, with options Red and Blue. Then reply with only the colour I chose. Do not use any other tool."
	askQuestion = "Which colour do you prefer?"
	askAnswer   = "Blue it is: a calm colour for the sky, the sea and the evening, and the one you chose."
)

// aiPane starts a machine whose claude is the fake harness playing
// scenario, opens the session of the project alpha in a window of cols x
// rows and returns the machine, the window and the path of the scenario
// the fake reads at its start.
func aiPane(t *testing.T, scenario string, cols, rows int) (*Machine, *Term, string) {
	t.Helper()
	m := newMachine(t, "desktop")
	dir := project(t, m, "alpha")
	path := aiFake(t, m, harness.Claude, scenario, dir)
	m.Start()
	x := openSession(t, m, plain(m, cols, rows), "alpha")
	return m, x, path
}

// aiAgent returns the agent of the kind ai in m's state, ok false when
// there is none.
func aiAgent(t *testing.T, m *Machine) (proto.Agent, bool) {
	t.Helper()
	for _, a := range snapshot(t, m).Agents {
		if a.Kind == proto.AgentAI {
			return a, true
		}
	}
	return proto.Agent{}, false
}

// waitAgent waits until m's server sees the pane's devtools ai with one of
// statuses.
func waitAgent(t *testing.T, m *Machine, statuses ...string) proto.Agent {
	t.Helper()
	var got proto.Agent
	eventually(t, 15*time.Second, "the server sees devtools ai "+strings.Join(statuses, " or "), func() bool {
		a, ok := aiAgent(t, m)
		got = a
		return ok && slices.Contains(statuses, a.Status)
	})
	return got
}

// hubStatus is the state cell of a row of the hub: its glyph and word.
func hubStatus(status string) string {
	g := ui.GlyphIdle
	switch status {
	case proto.StatusWorking:
		g = ui.GlyphWorking
	case proto.StatusBlocked:
		g = ui.GlyphBlocked
	case proto.StatusDone:
		g = ui.GlyphDone
	}
	return glyph(g) + " " + ui.AgentWord(status)
}

// The view of devtools ai draws rows that the helpers of the hub in
// suite_test.go take for the hub's (its messages start with the prompt
// glyph, its status bar says "● working" as a row of the hub does), so
// the scenarios in a pane tell the hub by its placeholder and look at
// the agents scope, whose rows name the pane's tab and the agent's kind.

// agentsHubOpen reports whether the hub shows its agents scope.
func agentsHubOpen(rows []string) bool {
	return strings.Contains(strings.Join(rows, "\n"), ui.Placeholder(ui.ScopeAgents, false))
}

// openAgentsHub opens the hub and tabs to its agents scope.
func openAgentsHub(t *testing.T, x *Term) {
	t.Helper()
	x.Key("prefix+o")
	waitText(t, x, 10*time.Second, ui.Placeholder(ui.ScopeAll, false))
	for i := 0; i < 3 && !agentsHubOpen(x.Screen()); i++ {
		x.Key("tab")
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !agentsHubOpen(x.Screen()) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitUntil(t, x, 5*time.Second, "the agents of the hub", agentsHubOpen)
}

// closeAgentsHub closes the hub with one escape: a second one would reach
// the view.
func closeAgentsHub(t *testing.T, x *Term) {
	t.Helper()
	x.Key("escape")
	waitUntil(t, x, 10*time.Second, "the hub closes", func(rows []string) bool { return !agentsHubOpen(rows) })
}

// aiRow reports whether the agents of the hub show the ai agent of the
// first tab with status.
func aiRow(rows []string, status string) bool {
	tab := ui.Number(1) + " " + proto.AgentAI
	for _, r := range rows[:max(0, len(rows)-1)] {
		if strings.Contains(r, tab) && strings.Contains(r, hubStatus(status)) {
			return true
		}
	}
	return false
}

func TestAiInADevtoolsPaneStreamsAndShowsItsStatusInTheHub(t *testing.T) {
	m, x, _ := aiPane(t, "claude-ask.ndjson", 120, 36)
	x.Type("devtools ai '" + askPrompt + "'\r")

	// The turn works for four seconds before its question.
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusWorking))
	waitAgent(t, m, proto.StatusWorking)
	openAgentsHub(t, x)
	waitUntil(t, x, 10*time.Second, "the hub shows the pane's agent working", func(rows []string) bool {
		return aiRow(rows, proto.StatusWorking)
	})

	// The question: the hub says the pane needs you.
	waitUntil(t, x, 15*time.Second, "the hub shows the pane's agent needing you", func(rows []string) bool {
		return aiRow(rows, proto.StatusBlocked)
	})
	waitAgent(t, m, proto.StatusBlocked)
	closeAgentsHub(t, x)
	waitText(t, x, 10*time.Second, askQuestion)
	x.Key("down")
	x.Key("enter")

	// The answer streams, a word every 40 ms.
	words := strings.Fields(askAnswer)
	waitText(t, x, 15*time.Second, strings.Join(words[:3], " "))
	if strings.Contains(strings.Join(x.Screen(), "\n"), "and the one you chose.") {
		t.Errorf("the answer was complete at its first words: no stream seen")
	}
	waitText(t, x, 15*time.Second, "and the one you chose.")
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))

	// Idle: the turn has ended and the window shows the pane, so it is
	// seen and not done.
	waitAgent(t, m, proto.StatusIdle)
	openAgentsHub(t, x)
	waitUntil(t, x, 10*time.Second, "the hub shows the pane's agent idle", func(rows []string) bool {
		return aiRow(rows, proto.StatusIdle)
	})
	closeAgentsHub(t, x)
}

func TestAiInADevtoolsPaneReflowsOnAResizeWhileStreaming(t *testing.T) {
	_, x, _ := aiPane(t, "claude-stream.ndjson", 100, 30)
	x.Type("devtools ai 'Tell me about the fox.'\r")

	// The pause after the thirtieth word: the turn is still streaming.
	waitText(t, x, 15*time.Second, strings.Join(foxBeforePause(), " "))
	waitText(t, x, 5*time.Second, viewStatus(proto.StatusWorking))
	if strings.Contains(strings.Join(x.Screen(), "\n"), "keep score.") {
		t.Fatal("the answer was complete before the resize")
	}
	// The window narrows; the server resizes the pane, and the view lays
	// the answer out again at the new width while it streams on.
	x.Resize(64, 30)
	waitText(t, x, 15*time.Second, "keep score.")
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
	reflowed(t, x, 64)
}

func TestAiInADevtoolsPaneDrawsAnImageInHalfBlocks(t *testing.T) {
	m, x, _ := aiPane(t, "claude-image.ndjson", 100, 30)
	img := placeImage(t, realDir(t, m.Home))
	x.Type("devtools ai\r")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	// The pane's server passes images on (graphics), so the view asks,
	// but the server answers the query only while a window that draws
	// images shows the pane. The window's terminal here names Ghostty and
	// answers the kitty query, but reports 256 colours, too few to carry
	// an image's id: the window does not claim graphics, the query goes
	// unanswered, and the view draws half blocks.
	sendImage(t, x, img)
	waitUntil(t, x, 10*time.Second, "the image in half blocks", func(rows []string) bool {
		return countOnScreen(rows, upperHalfBlock) > 20
	})
	if rows := x.Screen(); countOnScreen(rows, kittyPlaceholder) != 0 {
		t.Fatalf("kitty placeholders in a pane:\n%s", strings.Join(rows, "\n"))
	}
}

func TestAiInADevtoolsPaneOfAGraphicsWindowDrawsKittyPlaceholders(t *testing.T) {
	// The window's terminal names Ghostty, answers the kitty query and
	// reports 24-bit colour: the window claims graphics, the server
	// answers the pane's query, and the view draws placeholders, which the
	// window passes on with ids of its own.
	m := newMachine(t, "desktop")
	dir := project(t, m, "alpha")
	aiFake(t, m, harness.Claude, "claude-image.ndjson", dir)
	m.Start()
	x := openSession(t, m, graphicsWindow(m, 100, 30), "alpha")
	img := placeImage(t, realDir(t, m.Home))
	x.Type("devtools ai\r")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	sendImage(t, x, img)
	waitUntil(t, x, 10*time.Second, "the image in kitty placeholders", func(rows []string) bool {
		return countOnScreen(rows, kittyPlaceholder) > 20
	})
	if rows := x.Screen(); countOnScreen(rows, upperHalfBlock) != 0 {
		t.Fatalf("half blocks in a pane shown in a window that draws images:\n%s", strings.Join(rows, "\n"))
	}
	// The window sends the image on as a transmit (a=t) and a virtual
	// placement (a=p, U=1) under an id of its own, never as the view's
	// a=T, and every placeholder cell on its screen names that id.
	var outer uint32
	eventually(t, 10*time.Second, "the transmit and the placement of the image in the window's terminal", func() bool {
		ids := map[uint32]bool{}
		placed := map[uint32]bool{}
		for _, c := range x.Graphics() {
			switch {
			case c.Action == graphics.ActionTransmit && c.Size > 0:
				ids[c.ID] = true
			case c.Action == graphics.ActionPlace && c.Virtual:
				placed[c.ID] = true
			}
		}
		cells := x.Placeholders()
		if len(cells) == 0 {
			return false
		}
		outer = cells[0].ID
		for _, c := range cells {
			if c.ID != outer {
				return false
			}
		}
		return ids[outer] && placed[outer] && outer >= 0x100
	})
	for _, c := range x.Graphics() {
		if c.Action == graphics.ActionTransmitPlace {
			t.Errorf("the window passed on the view's a=T: %+v", c)
		}
	}
}

// imageIn reports whether the image of devtools ai is on the screen of x
// in kitty placeholders (kitty) or in half blocks, and nowhere in the
// other.
func imageIn(rows []string, kitty bool) bool {
	ph, hb := countOnScreen(rows, kittyPlaceholder), countOnScreen(rows, upperHalfBlock)
	if kitty {
		return ph > 20 && hb == 0
	}
	return hb > 20 && ph == 0
}

func TestAiInADevtoolsPaneFollowsTheWindowsThatShowIt(t *testing.T) {
	// The view decides kitty or half blocks as it starts and asks again
	// every few seconds: a window that draws no images, beside a graphics
	// one or instead of it after a detach, gets half blocks rather than
	// blank placeholders, and a graphics window alone gets placeholders
	// back.
	m := newMachine(t, "desktop")
	dir := project(t, m, "alpha")
	aiFake(t, m, harness.Claude, "claude-image.ndjson", dir)
	m.Start()
	x := openSession(t, m, graphicsWindow(m, 100, 30), "alpha")
	img := placeImage(t, realDir(t, m.Home))
	x.Type("devtools ai\r")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	sendImage(t, x, img)
	waitUntil(t, x, 10*time.Second, "the image in kitty placeholders", func(rows []string) bool { return imageIn(rows, true) })

	// A plain window opens the same session beside it: both draw half
	// blocks.
	y := Attach(t, m, plain(m, 100, 30), "switch", "alpha")
	waitShows(t, y, 15*time.Second, "", "alpha")
	waitUntil(t, y, 15*time.Second, "the image in half blocks in the plain window", func(rows []string) bool { return imageIn(rows, false) })
	waitUntil(t, x, 15*time.Second, "the image in half blocks in the graphics window", func(rows []string) bool { return imageIn(rows, false) })

	// The plain window detaches: placeholders again.
	y.Key("prefix+d")
	if code, out := y.Exit(); code != 0 {
		t.Fatalf("the plain window's detach: exit %d\n%s", code, out)
	}
	waitUntil(t, x, 15*time.Second, "the image in kitty placeholders again", func(rows []string) bool { return imageIn(rows, true) })

	// The graphics window detaches and the same running pane is opened
	// from a terminal that draws no images: half blocks.
	x.Key("prefix+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("the graphics window's detach: exit %d\n%s", code, out)
	}
	z := Attach(t, m, plain(m, 100, 30))
	waitShows(t, z, 15*time.Second, "", "alpha")
	waitUntil(t, z, 15*time.Second, "the image in half blocks after a reattach from a plain terminal", func(rows []string) bool { return imageIn(rows, false) })
}

// scenarioPrompt is the first message the user sends in a Claude scenario:
// the content of its first user frame from the client.
func scenarioPrompt(t *testing.T, scenario string) string {
	t.Helper()
	tr, err := aitest.Load(filepath.Join("testdata", "ai", scenario))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tr.Lines {
		if l.Kind != aitest.Client {
			continue
		}
		var f struct {
			Type    string `json:"type"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(l.Text), &f) == nil && f.Type == "user" && f.Message.Content != "" {
			return f.Message.Content
		}
	}
	t.Fatalf("%s: no user message", scenario)
	return ""
}

// cardHeader returns the row and the column of the header of the card of
// the command cmd on screen, open telling whether its mark says it is
// open; ok is false when it is not on screen.
func cardHeader(rows []string, cmd string) (y, x int, open, ok bool) {
	tool := ui.AI("tool-command")
	for i, r := range rows {
		j := strings.Index(r, cmd)
		if j < 0 {
			continue
		}
		// the tool in its column, then the argument
		before := strings.TrimRight(r[:j], " ")
		if !strings.HasSuffix(before, tool) || len(before) == j {
			continue
		}
		// the open or closed mark follows the argument
		after := strings.TrimLeft(r[j+len(cmd):], " ")
		return i, len([]rune(before)) - len([]rune(tool)), strings.HasPrefix(after, glyph(ui.GlyphDown)), true
	}
	return 0, 0, false, false
}

// foldLine returns the row and the column of the closed fold line of a
// turn on screen, its mark and what it counts first (the steps, or the
// reads, commands, tools, web searches, agents or failures of the turn);
// ok is false when none is on screen.
func foldLine(rows []string) (y, x int, ok bool) {
	mark := glyph(ui.GlyphRight) + " "
	for i, r := range rows {
		j := strings.Index(r, mark)
		if j < 0 {
			continue
		}
		rest := r[j+len(mark):]
		for n := 1; n <= 100; n++ {
			for _, w := range []string{"fold-steps", "fold-read", "fold-commands", "fold-tools", "fold-web", "fold-agents", "fold-failed"} {
				if strings.HasPrefix(rest, ui.AI(w, strconv.Itoa(n))) {
					return i, len([]rune(r[:j])), true
				}
			}
		}
	}
	return 0, 0, false
}

// click clicks the left button at column x and row y (from 0) with the
// SGR encoding the view asks for.
func click(x *Term, col, row int) {
	x.Type("\x1b[<0;" + strconv.Itoa(col+1) + ";" + strconv.Itoa(row+1) + "M")
	x.Type("\x1b[<0;" + strconv.Itoa(col+1) + ";" + strconv.Itoa(row+1) + "m")
}

func TestAiTakesABracketedPasteAndAMouseClick(t *testing.T) {
	_, x, _ := aiPane(t, "claude-tools.ndjson", 120, 40)
	x.Type("devtools ai\r")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))

	// The prompt arrives as one bracketed paste: it lands in the composer
	// whole and is not sent; enter sends it.
	prompt := scenarioPrompt(t, "claude-tools.ndjson")
	x.Type("\x1b[200~" + prompt + "\x1b[201~")
	waitText(t, x, 10*time.Second, prompt[:40])
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(strings.Join(x.Screen(), "\n"), viewStatus(proto.StatusWorking)) {
		t.Fatal("the paste was sent without enter")
	}
	x.Key("enter")

	// The turn ends with its result; the Bash card is a step, folded away
	// under the fold line.
	const cmd = "echo hi-from-bash && pwd"
	waitText(t, x, 15*time.Second, "Done. All four steps completed")
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
	if _, _, _, ok := cardHeader(x.Screen(), cmd); ok {
		t.Fatalf("the folded turn shows the card:\n%s", strings.Join(x.Screen(), "\n"))
	}
	fy, fx, ok := foldLine(x.Screen())
	if !ok {
		t.Fatalf("no fold line under the prompt:\n%s", strings.Join(x.Screen(), "\n"))
	}

	// A click on the fold line opens the fold: the card shows, closed.
	click(x, fx, fy)
	waitUntil(t, x, 10*time.Second, "the card of the command", func(rows []string) bool {
		_, _, _, ok := cardHeader(rows, cmd)
		return ok
	})
	output := func(rows []string) bool {
		for _, r := range rows {
			// beside the rail of the turn
			if strings.TrimSpace(strings.TrimLeft(r, " "+glyph(ui.GlyphDividerV))) == "hi-from-bash" {
				return true
			}
		}
		return false
	}
	if rows := x.Screen(); output(rows) {
		t.Fatalf("the closed card shows its output:\n%s", strings.Join(rows, "\n"))
	}

	// A click on its header opens it: the output shows under it.
	y, col, open, _ := cardHeader(x.Screen(), cmd)
	if open {
		t.Fatal("the card was open before the click")
	}
	click(x, col, y)
	waitUntil(t, x, 10*time.Second, "the card opens and shows the output", func(rows []string) bool {
		_, _, open, ok := cardHeader(rows, cmd)
		return ok && open && output(rows)
	})
}

// dragMouse presses the left button at column col0 and row row0 (from 0),
// moves to col1, row1 with it held and lets go there, in the SGR encoding
// with motion (mode 1002) the view asks for.
func dragMouse(x *Term, col0, row0, col1, row1 int) {
	at := func(code string, col, row int, end string) {
		x.Type("\x1b[<" + code + ";" + strconv.Itoa(col+1) + ";" + strconv.Itoa(row+1) + end)
	}
	at("0", col0, row0, "M")
	at("32", (col0+col1)/2, row1, "M")
	at("32", col1, row1, "M")
	at("0", col1, row1, "m")
}

func TestAiCopiesADragInItsTranscriptToTheWindowsClipboard(t *testing.T) {
	_, x, _ := aiPane(t, "claude-tools.ndjson", 120, 40)
	x.Type("devtools ai\r")
	waitText(t, x, 15*time.Second, ui.AI("placeholder"))
	x.Type(scenarioPrompt(t, "claude-tools.ndjson") + "\r")
	const said = "Done. All four steps completed"
	waitText(t, x, 15*time.Second, said)
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))

	// The drag over the agent's last words: the pane's terminal engine
	// takes the view's OSC 52, and the window writes it to its own
	// terminal (event.clipboard).
	var row, col int
	found := false
	for i, r := range x.Screen() {
		if j := strings.Index(r, said); j >= 0 {
			row, col, found = i, len([]rune(r[:j])), true
			break
		}
	}
	if !found {
		t.Fatalf("%q is not on screen", said)
	}
	dragMouse(x, col, row, col+len(said)-1, row)
	deadline := time.Now().Add(10 * time.Second)
	for {
		clips := x.Clipboard()
		if len(clips) > 0 && clips[len(clips)-1] == said {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the window's clipboard got %q, want %q; the screen:\n%s", clips, said, strings.Join(x.Screen(), "\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitText(t, x, 5*time.Second, ui.AI("copied", "1"))
}

// savedAI matches the record of a pane of state.json that resumes a
// conversation of devtools ai, and its id.
var savedAI = regexp.MustCompile(`"kind": "ai",\s*"id": "([0-9a-f-]{36})"`)

// savedConversation returns the id of the conversation of devtools ai
// that m's state.json resumes, "" when none.
func savedConversation(m *Machine) string {
	f, err := os.Open(filepath.Join(m.StateDir, "state.json"))
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return ""
	}
	if sm := savedAI.FindSubmatch(b); sm != nil {
		return string(sm[1])
	}
	return ""
}

// runsResume reports whether a process of m runs devtools ai resume id.
func runsResume(t *testing.T, m *Machine, id string) bool {
	t.Helper()
	procs, err := platform.Procs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if len(p.Args) == 4 && filepath.Base(p.Args[0]) == devtools && p.Args[1] == "ai" && p.Args[2] == "resume" && p.Args[3] == id {
			return true
		}
	}
	return false
}

// hostPids returns the pids of m's hosts that have a run file:
// <state>/ai/run/<pid>.json.
func hostPids(t *testing.T, m *Machine) []int {
	t.Helper()
	names, err := os.ReadDir(filepath.Join(m.StateDir, "ai", "run"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var pids []int
	for _, n := range names {
		if pid, err := strconv.Atoi(strings.TrimSuffix(n.Name(), ".json")); err == nil && strings.HasSuffix(n.Name(), ".json") {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestAiComesBackAfterAColdServerRestart(t *testing.T) {
	m, x, scenario := aiPane(t, "claude-text.ndjson", 100, 30)
	x.Type("devtools ai 'Remember the word heron.'\r")
	waitText(t, x, 15*time.Second, "I will remember the word heron.")
	waitText(t, x, 15*time.Second, viewStatus(proto.StatusIdle))
	waitAgent(t, m, proto.StatusIdle)
	var id string
	eventually(t, 15*time.Second, "state.json resumes the conversation", func() bool {
		id = savedConversation(m)
		return id != ""
	})

	var hosts []int
	eventually(t, 15*time.Second, "one host has a run file", func() bool {
		hosts = hostPids(t, m)
		return len(hosts) == 1
	})
	rf := runFile(t, m, hosts[0])

	// The next harness is the resumed one: it answers initialize and waits.
	setScenario(t, scenario, "claude-resumed.ndjson")
	// The cold restart: the server ends with SIGTERM and the programs of
	// its panes with it; the host, a job of the pane's shell, gets only
	// its hangup and stops its harness by itself: it ends, its harness
	// ends, and it removes its run file, which nothing else does while no
	// server runs. The new server starts the pane again when the window
	// shows it, with devtools ai resume <id> first.
	m.Stop()
	eventually(t, 5*time.Second, "the host and its harness have ended", func() bool {
		return gone(hosts[0]) && gone(rf.HarnessPid)
	})
	if slices.Contains(hostPids(t, m), hosts[0]) {
		t.Fatalf("the host %d left its run file: it did not stop by itself on its hangup", hosts[0])
	}
	m.Start()
	eventually(t, 30*time.Second, "the pane runs devtools ai resume "+id, func() bool { return runsResume(t, m, id) })
	stopped := ui.LocalPhrase("stopped")
	waitUntil(t, x, 30*time.Second, "the resumed conversation is shown", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return !strings.Contains(all, stopped) && strings.Contains(all, "Remember the word heron.") &&
			strings.Contains(all, "I will remember the word heron.") && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	waitAgent(t, m, proto.StatusIdle)
	if got := savedConversation(m); got != id {
		t.Fatalf("after the restart state.json resumes %q, want %q", got, id)
	}
}

// The texts of the scenario claude-long-turn: its prompt, the last word
// before its pause and the whole answer.
const (
	longPrompt  = "Count to ten, taking your time."
	longBefore  = "four, five,"
	longAnswer  = "One, two, three, four, five, six, seven, eight, nine, ten. Done counting."
	longPausing = 4 * time.Second
)

// recordStatus returns the last status m's record of the conversation id
// says, "" when it cannot be read.
func recordStatus(m *Machine, id string) string {
	f, err := os.Open(filepath.Join(m.StateDir, "ai", "conversations", id+".json"))
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return ""
	}
	var rec struct {
		Status string `json:"status_last"`
	}
	if json.Unmarshal(b, &rec) != nil {
		return ""
	}
	return rec.Status
}

// hangup closes the terminal of x as a terminal window that closes does:
// the kernel sends SIGHUP to the session of the terminal's program, and
// its side of the terminal is gone, so that a write returns EIO and a read
// EOF. Closing the master alone would hang up only once the Term's reader
// lets go of it: its read is a blocking one (the PTY's descriptor is in
// blocking mode), and holds the device open until the program writes
// again, which a view waiting for a paused turn does not. So the signal is
// sent as the kernel sends it, and the master closed with it.
func hangup(x *Term) {
	x.p.killGroup(syscall.SIGHUP)
	x.master.Close()
}

func TestAiOutsideDevtoolsSurvivesItsTerminalClosingMidTurnAndResumeAttaches(t *testing.T) {
	m := newMachine(t, "desktop")
	aiFake(t, m, harness.Claude, "claude-long-turn.ndjson", realDir(t, m.Home))
	// A server runs, so that the registration is seen to outlive the
	// terminal too: a conversation gone headless stays in the hub.
	m.Start()
	x := Attach(t, m, plain(m, 100, 30), "ai", longPrompt)
	host := x.Pid()
	rf := runFile(t, m, host)
	waitText(t, x, 15*time.Second, longBefore)
	waitHostLine(t, m, rf.ID, proto.StatusWorking)

	// The terminal closes while the turn runs: its hangup reaches the
	// host, the session leader of the terminal. Outside a pane the host
	// goes on headless, logging, and the turn runs to its end.
	began := time.Now()
	hangup(x)
	log := filepath.Join(m.StateDir, "ai", "log", rf.ID+".log")
	eventually(t, 10*time.Second, "the log of the headless host", func() bool {
		_, err := os.Stat(log)
		return err == nil
	})
	if x.Exited() {
		t.Fatal("the host ended with its terminal")
	}
	if got := runFile(t, m, host); got.ID != rf.ID || got.HarnessPid != rf.HarnessPid {
		t.Fatalf("after the hangup the run file says %+v, before %+v", got, rf)
	}
	if recordStatus(m, rf.ID) != proto.StatusWorking || time.Since(began) >= longPausing {
		t.Fatalf("the terminal closed after the turn (%q, %v after the hangup)", recordStatus(m, rf.ID), time.Since(began))
	}
	eventually(t, 15*time.Second, "the turn to end headless", func() bool { return recordStatus(m, rf.ID) == proto.StatusIdle })
	// The server still lists it, on the connection it had before the
	// hangup or on a new one, and has seen the turn end.
	waitHostLine(t, m, rf.ID, proto.StatusIdle)

	// devtools ai resume in a new terminal attaches to the running host:
	// it shows the finished turn, and no second harness starts.
	y := Attach(t, m, plain(m, 100, 30), "ai", "resume", rf.ID)
	waitUntil(t, y, 15*time.Second, "the finished turn", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, longPrompt) && strings.Contains(all, longAnswer) && strings.Contains(all, viewStatus(proto.StatusIdle))
	})
	if pids := hostPids(t, m); !slices.Equal(pids, []int{host}) {
		t.Fatalf("the hosts with a run file are %v, want only %d", pids, host)
	}
	if got := runFile(t, m, host); got.HarnessPid != rf.HarnessPid {
		t.Fatalf("the harness is %d now, was %d", got.HarnessPid, rf.HarnessPid)
	}

	// Leaving the view leaves the host running.
	y.Key("ctrl+d")
	code, out := y.Exit()
	if code != 0 || !strings.Contains(lines(out), ui.AI("goes-on", rf.ID)) || !strings.Contains(lines(out), ui.AI("resume-hint", rf.ID)) {
		t.Fatalf("devtools ai resume exited %d:\n%s", code, out)
	}
	if x.Exited() || gone(rf.HarnessPid) {
		t.Fatal("leaving the attached view ended the host or its harness")
	}

	// A SIGTERM ends the host, and its harness with it.
	if err := syscall.Kill(host, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code, _ := x.Exit(); code != 0 {
		t.Fatalf("the headless host exited %d", code)
	}
	eventually(t, 5*time.Second, "the fake Claude has ended", func() bool { return gone(rf.HarnessPid) })
	eventually(t, 5*time.Second, "devtools agents no longer lists "+rf.ID, func() bool {
		_, ok := hostLine(t, m, rf.ID)
		return !ok
	})
}

// agentLine is a line of devtools agents --json, as far as the test of a
// conversation outside devtools reads it.
type agentLine struct {
	Pane         string `json:"pane"`
	Session      string `json:"session"`
	Kind         string `json:"kind"`
	Status       string `json:"status"`
	Title        string `json:"title"`
	Cwd          string `json:"cwd"`
	Machine      string `json:"machine"`
	Conversation string `json:"conversation"`
}

// hostLine runs devtools agents --json on m and returns its line of the
// conversation id, ok false when it has none.
func hostLine(t *testing.T, m *Machine, id string) (agentLine, bool) {
	t.Helper()
	r := m.RunWith(RunOptions{}, "agents", "--json")
	if r.Exit != 0 {
		t.Fatalf("devtools agents --json exited %d:\n%s%s", r.Exit, r.Stdout, r.Stderr)
	}
	for _, l := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if l == "" {
			continue
		}
		var a agentLine
		if err := json.Unmarshal([]byte(l), &a); err != nil {
			t.Fatalf("a line of devtools agents --json is not JSON: %q", l)
		}
		if a.Conversation == id {
			return a, true
		}
	}
	return agentLine{}, false
}

// waitHostLine waits until devtools agents --json on m lists the
// conversation id with status.
func waitHostLine(t *testing.T, m *Machine, id, status string) agentLine {
	t.Helper()
	var got agentLine
	eventually(t, 10*time.Second, "devtools agents lists "+id+" "+status, func() bool {
		a, ok := hostLine(t, m, id)
		got = a
		return ok && a.Status == status
	})
	return got
}

func TestAiOutsideDevtoolsShowsInTheAgentsOfTheServerUntilItEnds(t *testing.T) {
	m := newMachine(t, "desktop")
	home := realDir(t, m.Home)
	aiFake(t, m, harness.Claude, "claude-long-turn.ndjson", home)
	m.Start()
	x := Attach(t, m, plain(m, 100, 30), "ai", longPrompt)
	rf := runFile(t, m, x.Pid())

	// The turn pauses for four seconds after its fifth word: the server
	// has the conversation, working, though no pane runs it.
	waitText(t, x, 15*time.Second, longBefore)
	a := waitHostLine(t, m, rf.ID, proto.StatusWorking)
	want := agentLine{Kind: proto.AgentAI, Status: proto.StatusWorking, Title: longPrompt, Cwd: home, Conversation: rf.ID}
	if a != want {
		t.Fatalf("devtools agents lists the conversation as %+v, want %+v", a, want)
	}
	if n := len(snapshot(t, m).Panes); n != 0 {
		t.Fatalf("the server has %d panes, want none", n)
	}

	// Idle after the turn.
	waitText(t, x, 15*time.Second, longAnswer)
	waitHostLine(t, m, rf.ID, proto.StatusIdle)

	// Quitting ends the conversation, and its line goes with it.
	x.Key("ctrl+d")
	if code, out := x.Exit(); code != 0 {
		t.Fatalf("devtools ai exited %d:\n%s", code, out)
	}
	ended := time.Now()
	eventually(t, 5*time.Second, "devtools agents no longer lists "+rf.ID, func() bool {
		_, ok := hostLine(t, m, rf.ID)
		return !ok
	})
	t.Logf("the line went %v after the view ended", time.Since(ended).Round(time.Millisecond))
}
