package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/png"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/testkit"
	"devtools/internal/ui"
	"devtools/internal/vt"
)

// newKittyModel is a view of c at w by h on a terminal of 24-bit colour
// that reads its input (so it asks about kitty graphics), outside a
// devtools pane or inside one, which has sent its query: it is answered
// (kittyAnswers) before the test goes on.
func newKittyModel(t *testing.T, c conv.Conversation, w, h int, inPane bool) *Model {
	t.Helper()
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: inPane, Place: "devtools/feature-ai"}, w, h, nil, truecolorLook)
	m.Init()
	kittyAnswers(m, true)
	return m
}

// kittyAnswers hands the model the terminal's answers to the query, as a
// kitty of today gives them: its OK, its version and then DA1's when
// kitty, DA1's alone otherwise.
func kittyAnswers(m *Model, kittyFirst bool) {
	if kittyFirst {
		m.Update(uv.KittyGraphicsEvent{Options: kitty.Options{ID: kittyQueryID}, Payload: []byte("OK")})
		m.Update(tea.TerminalVersionMsg{Name: kittyVersion})
	}
	m.Update(uv.PrimaryDeviceAttributesEvent{62, 22})
}

// kittyVersion is what kitty 0.35.2 answers XTVERSION with.
const kittyVersion = "kitty(0.35.2)"

// initRaws are the Raw writes of the commands of Init, run without the
// ones that would wait (the model is paced by the test, and has no
// terminal to watch).
func initRaws(t *testing.T, m *Model) []string {
	t.Helper()
	return runCmds(t, m, m.Init(), false).raws
}

// kittyOK is kitty's answer to the query.
var kittyOK = uv.KittyGraphicsEvent{Options: kitty.Options{ID: kittyQueryID}, Payload: []byte("OK")}

func TestKittyIsUsedOnlyWhenItsAnswerComesBeforeTheDA1AnswerFromATerminalThatDrawsPlaceholders(t *testing.T) {
	for _, c := range []struct {
		name    string
		answers []tea.Msg
		kitty   bool
	}{
		{"kitty, its version, then DA1", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: kittyVersion}, uv.PrimaryDeviceAttributesEvent{62}}, true},
		{"ghostty, its version, then DA1", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "ghostty 1.2.3"}, uv.PrimaryDeviceAttributesEvent{62}}, true},
		{"a build of ghostty's tip", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "ghostty 1.3.0-main+4f1c2a9"}, uv.PrimaryDeviceAttributesEvent{62}}, true},
		// Answering the query says nothing of Unicode placeholders: kitty
		// before 0.28 and other terminals that take kitty images do not
		// draw them, and a terminal that does not name itself is not
		// known to.
		{"kitty, then DA1 without a version", []tea.Msg{kittyOK, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"kitty 0.27, older than placeholders", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "kitty(0.27.1)"}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"wezterm", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "WezTerm 20240203-110809-5046fc22"}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"konsole", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "Konsole 24.02.1"}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"ghostty's engine embedded", []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: "libghostty"}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"a version after DA1", []tea.Msg{kittyOK, uv.PrimaryDeviceAttributesEvent{62}, tea.TerminalVersionMsg{Name: kittyVersion}}, false},
		{"a version but no kitty answer", []tea.Msg{tea.TerminalVersionMsg{Name: kittyVersion}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"DA1 alone", []tea.Msg{uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"DA1, then kitty", []tea.Msg{uv.PrimaryDeviceAttributesEvent{62}, kittyOK, tea.TerminalVersionMsg{Name: kittyVersion}}, false},
		{"an error, then DA1", []tea.Msg{uv.KittyGraphicsEvent{Options: kitty.Options{ID: kittyQueryID}, Payload: []byte("ENOTSUPPORTED:")}, tea.TerminalVersionMsg{Name: kittyVersion}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"another image's answer, then DA1", []tea.Msg{uv.KittyGraphicsEvent{Options: kitty.Options{ID: 7}, Payload: []byte("OK")}, tea.TerminalVersionMsg{Name: kittyVersion}, uv.PrimaryDeviceAttributesEvent{62}}, false},
		{"no answer yet", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newModelWith(t, Options{Conv: aitest.NewConversation(fakeState(harness.Claude)), In: strings.NewReader("")}, 80, 24, nil, truecolorLook)
			raws := initRaws(t, m)
			if len(raws) != 1 || raws[0] != kittyQuery() {
				t.Fatalf("Init wrote %q, want the query alone", raws)
			}
			if q := raws[0]; !strings.HasPrefix(q, "\x1b_G") || !strings.Contains(q, "a=q") || !strings.Contains(q, "i="+strconv.Itoa(kittyQueryID)) || !strings.HasSuffix(q, "\x1b\\\x1b[>q\x1b[c") {
				t.Fatalf("the query is %q: not a kitty query followed by XTVERSION and DA1", q)
			}
			for _, msg := range c.answers {
				m.Update(msg)
			}
			if got := m.imgs.mode == imageKitty; got != c.kitty {
				t.Fatalf("kitty is used: %v, want %v (mode %d)", got, c.kitty, m.imgs.mode)
			}
			// A later DA1 changes nothing.
			m.Update(uv.PrimaryDeviceAttributesEvent{62})
			if got := m.imgs.mode == imageKitty; got != c.kitty && len(c.answers) > 0 {
				t.Fatalf("a second DA1 answer changed kitty to %v", got)
			}
		})
	}

	// Without colour of 24 bits the ids cannot be carried: half blocks.
	m := newModelWith(t, Options{Conv: aitest.NewConversation(fakeState(harness.Claude)), In: strings.NewReader("")}, 80, 24, nil, ui.ThemeOptions{UTF8: true})
	m.Init()
	kittyAnswers(m, true)
	if m.imgs.mode != imageHalf16 {
		t.Fatalf("mode %d on a terminal of 16 colours that answered kitty", m.imgs.mode)
	}
	// Without input to read the answers from, no query.
	m = newModelIn(t, aitest.NewConversation(fakeState(harness.Claude)), 80, 24, nil, truecolorLook)
	if raws := initRaws(t, m); len(raws) != 0 {
		t.Fatalf("a view without input asked: %q", raws)
	}
}

func TestInsideAPaneImagesAreAlwaysHalfBlocks(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true}, 80, 24, nil, truecolorLook)
	if raws := initRaws(t, m); len(raws) != 0 {
		t.Fatalf("a view in a pane wrote %q as it started", raws)
	}
	// Even a terminal that answers as kitty does is not taken for one.
	kittyAnswers(m, true)
	userImages(c, "u1", "Look.", sunset(t))
	feed(m)
	settleImages(t, m)
	if m.imgs.mode != imageHalfRGB {
		t.Fatalf("mode %d in a pane", m.imgs.mode)
	}
	_, cmd := m.Update(kittyTickMsg{gen: m.imgs.tickGen})
	if r := runCmds(t, m, cmd, true); len(r.raws) != 0 {
		t.Fatalf("a view in a pane wrote %q", r.raws)
	}
	if countCells(m, upperHalf) == 0 {
		t.Fatalf("no half blocks:\n%s", screenText(m))
	}
}

// kittyChunks splits a Raw write of kitty commands into its commands: the
// keys and the payload of each.
func kittyChunks(t *testing.T, s string) (keys []map[string]string, payloads []string) {
	t.Helper()
	for s != "" {
		if !strings.HasPrefix(s, "\x1b_G") {
			t.Fatalf("not a kitty command: %q", s[:min(len(s), 40)])
		}
		end := strings.Index(s, "\x1b\\")
		if end < 0 {
			t.Fatalf("a kitty command without its end: %q", s[:min(len(s), 40)])
		}
		body := s[3:end]
		s = s[end+2:]
		k, payload, _ := strings.Cut(body, ";")
		m := map[string]string{}
		for kv := range strings.SplitSeq(k, ",") {
			a, b, _ := strings.Cut(kv, "=")
			m[a] = b
		}
		keys = append(keys, m)
		payloads = append(payloads, payload)
	}
	return keys, payloads
}

func TestTheKittyTransmitIsSentAfterTheFirstFrameAndInChunksOver4KB(t *testing.T) {
	dir := t.TempDir()
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader("")}, 120, 40, nil, truecolorLook)
	for _, raw := range initRaws(t, m) {
		if strings.Contains(raw, "a=T") {
			t.Fatalf("Init transmits: %q", raw)
		}
	}
	kittyAnswers(m, true)
	big := noisePNG(t, dir, "noise.png", 120, 90)
	userImages(c, "u1", "Noise.", big)
	// The message's frame asks for the image to be read; the frame that
	// draws it asks for a tick, and nothing is sent before the tick.
	_, cmd := m.Update(eventsMsg{events: drainNow(m)})
	r := runCmds(t, m, cmd, false)
	if len(r.transmits()) != 0 {
		t.Fatal("an image was transmitted before the tick")
	}
	if len(r.ticks) != 1 || m.imgs.pix[big] == nil {
		t.Fatalf("%d ticks, want 1; read: %v", len(r.ticks), m.imgs.pix[big] != nil)
	}
	_, cmd = m.Update(r.ticks[0])
	tr := runCmds(t, m, cmd, false).transmits()
	if len(tr) != 1 {
		t.Fatalf("%d transmits after the tick, want 1", len(tr))
	}
	keys, payloads := kittyChunks(t, tr[0])
	if len(keys) < 2 {
		t.Fatalf("a transmit of %d bytes in %d command", len(tr[0]), len(keys))
	}
	var target *imageTarget
	for _, tg := range m.imgs.pix[big].targets {
		target = tg
	}
	first := keys[0]
	for k, v := range map[string]string{"a": "T", "U": "1", "q": "2", "f": "100", "m": "1", "i": strconv.Itoa(int(target.id)), "c": strconv.Itoa(target.cols), "r": strconv.Itoa(target.rows)} {
		if first[k] != v {
			t.Errorf("the first chunk has %s=%q, want %q (%v)", k, first[k], v, first)
		}
	}
	var all strings.Builder
	for i, p := range payloads {
		if len(p) > kittyChunk {
			t.Errorf("chunk %d carries %d bytes", i, len(p))
		}
		all.WriteString(p)
		if i == 0 {
			continue
		}
		want := "1"
		if i == len(payloads)-1 {
			want = "0"
		}
		if keys[i]["m"] != want || keys[i]["a"] != "" || keys[i]["i"] != "" {
			t.Errorf("chunk %d has the keys %v, want m=%s and no others but q", i, keys[i], want)
		}
	}
	data, err := base64.StdEncoding.DecodeString(all.String())
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != 120 || img.Bounds().Dy() != 90 {
		t.Fatalf("the image sent: %v, %v", img, err)
	}

	// Sent once: the next frames and ticks send nothing.
	_, cmd = m.Update(tickMsg{})
	if r := runCmds(t, m, cmd, true); len(r.transmits()) != 0 {
		t.Fatal("the image was sent again")
	}

	// A small image is one command without m.
	small := noisePNG(t, dir, "small.png", 4, 4)
	userImages(c, "u2", "Small.", small)
	feed(m)
	var small1 []string
	for p := range m.imgs.loading {
		_, cmd := m.Update(loadImage(p))
		small1 = append(small1, runCmds(t, m, cmd, true).transmits()...)
	}
	if len(small1) != 1 {
		t.Fatalf("%d transmits of the small image", len(small1))
	}
	if keys, _ := kittyChunks(t, small1[0]); len(keys) != 1 || keys[0]["m"] != "" || keys[0]["a"] != "T" {
		t.Fatalf("the small image went as %v", keys)
	}
}

// drainNow takes the events the model's subscription holds now.
func drainNow(m *Model) []conv.Event {
	evs, _ := drain(m.sub, nil)
	return evs
}

func TestTheKittyTransmitIsSentAgainAfterAScreenSwitch(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newKittyModel(t, c, 120, 40, false)
	userImages(c, "u1", "Again.", sunset(t))
	feed(m)
	var sent []string
	for p := range m.imgs.loading {
		_, cmd := m.Update(loadImage(p))
		sent = append(sent, runCmds(t, m, cmd, true).transmits()...)
	}
	if len(sent) != 1 {
		t.Fatalf("%d transmits, want 1", len(sent))
	}
	// A tick of before the switch, still on its way, sends nothing.
	stale := kittyTickMsg{gen: m.imgs.tickGen}
	_, cmd := m.Update(tea.ResumeMsg{})
	r := runCmds(t, m, cmd, false)
	if len(r.transmits()) != 0 || len(r.ticks) != 1 {
		t.Fatalf("the switch sent %d transmits at once and %d ticks, want none and one", len(r.transmits()), len(r.ticks))
	}
	_, cmd = m.Update(stale)
	if len(runCmds(t, m, cmd, false).transmits()) != 0 {
		t.Fatal("a tick of before the switch sent the image")
	}
	_, cmd = m.Update(r.ticks[0])
	again := runCmds(t, m, cmd, false).transmits()
	if len(again) != 1 || again[0] != sent[0] {
		t.Fatalf("after the switch: %d transmits, the same as before: %v", len(again), len(again) == 1 && again[0] == sent[0])
	}
}

func TestPlaceholderCellsCarryTheImageIdAndTheirRowAndColumn(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newKittyModel(t, c, 120, 40, false)
	path := sunset(t)
	userImages(c, "u1", "Where is the sun?", path)
	feed(m)
	settleImages(t, m)
	var target *imageTarget
	for _, tg := range m.imgs.pix[path].targets {
		target = tg
	}
	if target == nil || target.id < kittyFirstID {
		t.Fatalf("no kitty target: %+v", target)
	}
	if cols, rows := fitCells(48, 36, m.mainWidth()-2, 40/imageRowsShare); target.cols != cols || target.rows != rows {
		t.Fatalf("the target is %dx%d cells, want %dx%d", target.cols, target.rows, cols, rows)
	}
	// Find the top left placeholder, then check every cell of the image.
	w, h := m.canvas.Size()
	x0, y0 := -1, -1
	for y := 0; y < h && x0 < 0; y++ {
		for x := range w {
			if strings.HasPrefix(m.canvas.At(x, y).S, string(kitty.Placeholder)) {
				x0, y0 = x, y
				break
			}
		}
	}
	if x0 < 0 {
		t.Fatalf("no placeholder on screen:\n%s", screenText(m))
	}
	n := 0
	for r := range target.rows {
		for col := range target.cols {
			cell := m.canvas.At(x0+col, y0+r)
			want := string([]rune{kitty.Placeholder, kitty.Diacritic(r), kitty.Diacritic(col)})
			if cell.S != want || cell.W != 1 || cell.Style.Fg != (screen.Color{Kind: 3, V: target.id}) {
				t.Fatalf("cell %d,%d of the image is %+v, want %q in the foreground %#x", col, r, cell, want, target.id)
			}
			n++
		}
	}
	if cell := m.canvas.At(x0+target.cols, y0); strings.HasPrefix(cell.S, string(kitty.Placeholder)) {
		t.Fatal("the image is wider than its target")
	}
	// The frame encodes them as they are: one cluster of one cell each.
	if !strings.Contains(m.canvas.Render(), string([]rune{kitty.Placeholder, kitty.Diacritic(0), kitty.Diacritic(0)})) {
		t.Fatal("the frame lost the placeholders")
	}
	if n != target.cols*target.rows {
		t.Fatalf("%d cells", n)
	}
}

// ptyView runs the view of c on a new pty of w by h with the environment
// env, in the model m it returns, until the test ends or stop is called;
// the output of the terminal is collected in out, and answer, when set,
// sees every read of it first and may write to the terminal's input.
type ptyView struct {
	m      *Model
	out    *lockedBuffer
	master *os.File
	stop   func()
	done   chan error
}

func runPtyView(t *testing.T, c conv.Conversation, w, h int, answer func(seen string, in io.Writer)) *ptyView {
	t.Helper()
	master, slave := testkit.OpenPTY(t, w, h)
	env := []string{"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"}
	look := ui.ThemeOptions{UTF8: true, Colors: 16}
	theme, err := ui.NewTheme(look)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := New(Options{Conv: c, In: slave, Out: slave, Env: env, Context: ctx}, look, theme)
	m.term = newTerminal()
	v := &ptyView{m: m, out: &lockedBuffer{}, master: master, done: make(chan error, 1)}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				v.out.Write(buf[:n])
				if answer != nil {
					answer(v.out.String(), master)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		_, err := runProgram(ctx, m, m.term, slave, slave, env, 0, 0)
		v.done <- err
	}()
	stopped := false
	v.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-v.done:
		case <-time.After(10 * time.Second):
			t.Error("the view did not end")
		}
		m.Close()
	}
	t.Cleanup(v.stop)
	return v
}

// settled waits until the output holds want and then does not grow for
// quiet, and returns it.
func (v *ptyView) settled(t *testing.T, want string, quiet time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	last, since := "", time.Now()
	for {
		s := v.out.String()
		if s != last {
			last, since = s, time.Now()
		}
		if strings.Contains(s, want) && time.Since(since) >= quiet {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("the output did not settle with %q in it; %d bytes", want, len(s))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// kittyTerminal answers the query as kitty does: its OK and its version,
// then DA1's answer, once.
func kittyTerminal(kittyToo bool) func(seen string, in io.Writer) {
	done := false
	return func(seen string, in io.Writer) {
		if done || !strings.Contains(seen, "\x1b[c") {
			return
		}
		done = true
		if kittyToo {
			io.WriteString(in, "\x1b_Gi="+strconv.Itoa(kittyQueryID)+";OK\x1b\\")
			io.WriteString(in, "\x1bP>|"+kittyVersion+"\x1b\\")
		}
		io.WriteString(in, "\x1b[?62;22c")
	}
}

func TestAReplayThroughTheGhosttyEngineMatchesTheCanvasWithPlaceholders(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	v := runPtyView(t, c, 80, 24, kittyTerminal(true))
	v.settled(t, "Write a message", 100*time.Millisecond)
	userImages(c, "u1", "Replay me.", sunset(t))
	out := v.settled(t, "a=T", 300*time.Millisecond)
	if !strings.Contains(out, string(kitty.Placeholder)) {
		t.Fatal("no placeholder was written")
	}
	v.stop()
	if v.m.imgs.mode != imageKitty {
		t.Fatalf("the view drew in mode %d", v.m.imgs.mode)
	}
	// The transmit went out after the alternate screen was entered.
	if alt, tr := strings.Index(out, "\x1b[?1049h"), strings.Index(out, "a=T"); alt < 0 || tr < alt {
		t.Fatalf("the transmit at %d comes before the alternate screen at %d", tr, alt)
	}
	term := vt.New(vt.Options{Cols: 80, Rows: 24})
	defer term.Close()
	term.Write([]byte(out))
	// The engine's rows end without the reset the canvas writes after a
	// styled last cell; the grammar is otherwise the same.
	lines := v.m.canvas.Lines()
	for y := range 24 {
		if got, want := term.Row(y), strings.TrimSuffix(lines[y], "\x1b[0m"); got != want {
			t.Errorf("row %d:\n engine %q\n canvas %q", y, got, want)
		}
	}
}

func TestAStaticImageIsNotWrittenAgainOnEveryFrame(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	v := runPtyView(t, c, 80, 24, kittyTerminal(false))
	v.settled(t, "Write a message", 100*time.Millisecond)
	userImages(c, "u1", "Still.", sunset(t))
	before := v.settled(t, upperHalf, 300*time.Millisecond)
	// A key that changes the composer paints a frame: it writes the
	// composer's row, not the image's.
	v.master.WriteString("x")
	deadline := time.Now().Add(10 * time.Second)
	for len(v.out.String()) == len(before) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	after := v.settled(t, "", 300*time.Millisecond)
	frame := after[len(before):]
	if frame == "" {
		t.Fatal("the key painted nothing")
	}
	if strings.Contains(frame, upperHalf) || strings.Contains(frame, lowerHalf) || len(frame) > 200 {
		t.Fatalf("a key wrote %d bytes, the image among them: %q", len(frame), frame)
	}
	t.Logf("the frame of a key wrote %d bytes, after %d bytes with the image", len(frame), len(before))
}

// collect runs cmd and the commands of the batches and sequences it
// returns, and returns their messages without handing any to the model.
func collect(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	var out []tea.Msg
	switch msg := msg.(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			out = append(out, collect(c)...)
		}
	default:
		if v := reflect.ValueOf(msg); v.IsValid() && v.Kind() == reflect.Slice && v.Type().Elem() == reflect.TypeFor[tea.Cmd]() {
			// A sequence: its commands, in order.
			for i := range v.Len() {
				out = append(out, collect(v.Index(i).Interface().(tea.Cmd))...)
			}
			return out
		}
		if msg != nil {
			out = append(out, msg)
		}
	}
	return out
}

// pendingTransmit is a kitty view of c showing image path, its target and
// the commands of the tick that make its transmit, not run yet.
func pendingTransmit(t *testing.T, c *aitest.Conversation, path string) (*Model, *imageTarget, tea.Cmd) {
	t.Helper()
	m := newKittyModel(t, c, 120, 40, false)
	userImages(c, "u1", "Soon gone.", path)
	feed(m)
	var ticks []kittyTickMsg
	for p := range m.imgs.loading {
		_, cmd := m.Update(loadImage(p))
		ticks = append(ticks, runCmds(t, m, cmd, false).ticks...)
	}
	if len(ticks) != 1 {
		t.Fatalf("%d ticks, want 1", len(ticks))
	}
	var target *imageTarget
	for _, tg := range m.imgs.pix[path].targets {
		target = tg
	}
	_, encode := m.Update(ticks[0])
	if !target.pending || target.sent {
		t.Fatalf("the tick left the target %+v, want its transmit pending", target)
	}
	return m, target, encode
}

// dropItems takes every item off the view, as a child closed or a
// compaction does: their images are let go.
func dropItems(m *Model, c *aitest.Conversation) {
	st := c.Snapshot()
	st.Items = nil
	m.tr.sync(&st)
}

func TestATransmitOfAnImageLetGoWhileItWasMadeIsNeverWritten(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m, target, encode := pendingTransmit(t, c, sunset(t))
	// The image is let go while its PNG is being made: kitty has nothing
	// of it, so nothing is freed.
	dropItems(m, c)
	_, cmd := m.Update(tickMsg{})
	if r := runCmds(t, m, cmd, true); len(r.raws) != 0 {
		t.Fatalf("letting go of an image not sent yet wrote %q", r.raws)
	}
	// The transmit made after that is dropped, not written.
	if r := runCmds(t, m, encode, true); len(r.raws) != 0 {
		t.Fatalf("the transmit of an image let go was written: %d writes, the first %.60q", len(r.raws), r.raws[0])
	}
	if target.sent {
		t.Fatal("the target let go counts as sent")
	}
}

func TestAFreeIsNeverWrittenBeforeTheTransmitOfItsImage(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m, target, encode := pendingTransmit(t, c, sunset(t))
	// The transmit is made and its Raw returned, but bubbletea has not
	// taken it yet.
	var raw tea.RawMsg
	for _, msg := range collect(encode) {
		enc, ok := msg.(kittyEncodedMsg)
		if !ok {
			continue
		}
		_, cmd := m.Update(enc)
		for _, out := range collect(cmd) {
			if r, ok := out.(tea.RawMsg); ok {
				raw = r
			}
		}
	}
	if !strings.Contains(fmt.Sprint(raw.Msg), "a=T") || !target.sent {
		t.Fatalf("no transmit was returned: %.60q, sent %v", fmt.Sprint(raw.Msg), target.sent)
	}
	// The image is let go meanwhile: its free waits for the transmit.
	dropItems(m, c)
	_, cmd := m.Update(tickMsg{})
	for _, msg := range collect(cmd) {
		if r, ok := msg.(tea.RawMsg); ok {
			t.Fatalf("a write went out while the transmit was on its way: %q", fmt.Sprint(r.Msg))
		}
	}
	// Once bubbletea took the transmit, the free follows.
	_, cmd = m.Update(raw)
	var next []string
	for _, msg := range collect(cmd) {
		if r, ok := msg.(tea.RawMsg); ok {
			next = append(next, fmt.Sprint(r.Msg))
		}
	}
	if len(next) != 1 || next[0] != kittyFree(target.id) {
		t.Fatalf("after the transmit: %q, want the free of image %d", next, target.id)
	}
}

func TestQuittingFreesEveryImageBeforeLeavingTheAlternateScreen(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	v := runPtyView(t, c, 80, 24, kittyTerminal(true))
	v.settled(t, "Write a message", 100*time.Millisecond)
	userImages(c, "u1", "Free me.", sunset(t))
	out := v.settled(t, "a=T", 300*time.Millisecond)
	sub := regexp.MustCompile("\x1b_G[^;]*a=T[^;]*").FindString(out)
	idKey := regexp.MustCompile(`\bi=(\d+)`).FindStringSubmatch(sub)
	if idKey == nil {
		t.Fatalf("the transmit names no id: %q", sub)
	}
	id, _ := strconv.Atoi(idKey[1])
	if _, err := v.master.WriteString("\x04"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-v.done:
		v.done <- err
	case <-time.After(10 * time.Second):
		t.Fatal("ctrl+d did not end the view")
	}
	out = v.settled(t, "\x1b[?1049l", 200*time.Millisecond)
	free, leave := strings.Index(out, kittyFree(uint32(id))), strings.LastIndex(out, "\x1b[?1049l")
	if free < 0 || free > leave {
		t.Fatalf("the free of image %d is at %d, the alternate screen left at %d", id, free, leave)
	}
}

func TestAViewWithoutKittyImagesQuitsAtOnce(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newKittyModel(t, c, 80, 24, false)
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	msgs := collect(cmd)
	if len(msgs) != 1 {
		t.Fatalf("ctrl+d returned %v, want the quit alone", msgs)
	}
	if _, ok := msgs[0].(tea.QuitMsg); !ok {
		t.Fatalf("ctrl+d returned %T, want the quit", msgs[0])
	}
}

// paneVersion is what a devtools pane answers XTVERSION with
// (vt.SetIdentity).
const paneVersion = "devtools 0.9.0+dirty build-host"

// paneAnswers are a pane's answers to the query while a window that draws
// images shows it: the server's OK, the pane's version, then DA1.
var paneAnswers = []tea.Msg{kittyOK, tea.TerminalVersionMsg{Name: paneVersion}, uv.PrimaryDeviceAttributesEvent{62, 22}}

func TestInAPaneWithGraphicsTheViewAsksAndUsesPlaceholders(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true, PaneGraphics: true}, 120, 40, nil, truecolorLook)
	if raws := initRaws(t, m); len(raws) != 1 || raws[0] != kittyQuery() {
		t.Fatalf("Init wrote %q in a pane with graphics, want the query alone", raws)
	}
	for _, msg := range paneAnswers {
		m.Update(msg)
	}
	if !m.imgs.kitty.on {
		t.Fatalf("a pane with graphics that answered the query and named devtools is not taken for kitty: %+v", m.imgs.kitty)
	}
	path := sunset(t)
	userImages(c, "u1", "Where is the sun?", path)
	feed(m)
	var sent []string
	for p := range m.imgs.loading {
		_, cmd := m.Update(loadImage(p))
		sent = append(sent, runCmds(t, m, cmd, true).transmits()...)
	}
	if m.imgs.mode != imageKitty {
		t.Fatalf("mode %d in a pane with graphics, want kitty", m.imgs.mode)
	}
	if len(sent) != 1 {
		t.Fatalf("%d transmits in a pane with graphics, want 1", len(sent))
	}
	if countCells(m, upperHalf) != 0 || !strings.Contains(screenText(m), string(kitty.Placeholder)) {
		t.Fatalf("the image is not drawn with placeholders:\n%s", screenText(m))
	}

	// Inside such a pane the terminals that count outside still count,
	// and the engine's default answer still does not.
	for version, want := range map[string]bool{kittyVersion: true, "libghostty": false, "tmux 3.4": false} {
		m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true, PaneGraphics: true}, 80, 24, nil, truecolorLook)
		m.Init()
		m.Update(kittyOK)
		m.Update(tea.TerminalVersionMsg{Name: version})
		m.Update(uv.PrimaryDeviceAttributesEvent{62})
		if m.imgs.kitty.on != want {
			t.Errorf("a pane with graphics that names itself %q: kitty %v, want %v", version, m.imgs.kitty.on, want)
		}
	}
	// Outside a pane a devtools answer counts no more than any other, and
	// PaneGraphics without InPane changes nothing.
	for _, o := range []Options{{Conv: c, In: strings.NewReader("")}, {Conv: c, In: strings.NewReader(""), PaneGraphics: true}} {
		m := newModelWith(t, o, 80, 24, nil, truecolorLook)
		m.Init()
		for _, msg := range paneAnswers {
			m.Update(msg)
		}
		if m.imgs.kitty.on {
			t.Errorf("a view outside a pane (PaneGraphics %v) took a devtools answer for kitty", o.PaneGraphics)
		}
	}
}

func TestInAPaneWithoutTheCapabilityTheViewNeverAsksAndDrawsHalfBlocks(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true}, 80, 24, nil, truecolorLook)
	if raws := initRaws(t, m); len(raws) != 0 {
		t.Fatalf("a view in a pane without graphics wrote %q as it started", raws)
	}
	// An older server answers the query from its engine and names itself
	// as a newer one would: without the capability neither counts.
	for _, msg := range paneAnswers {
		m.Update(msg)
	}
	if m.imgs.kitty.on || m.imgs.kitty.probe != kittyUnasked {
		t.Fatalf("a pane without graphics took the answers: %+v", m.imgs.kitty)
	}
	userImages(c, "u1", "Look.", sunset(t))
	feed(m)
	settleImages(t, m)
	if m.imgs.mode != imageHalfRGB {
		t.Fatalf("mode %d in a pane without graphics", m.imgs.mode)
	}
	_, cmd := m.Update(kittyTickMsg{gen: m.imgs.tickGen})
	if r := runCmds(t, m, cmd, true); len(r.raws) != 0 {
		t.Fatalf("a view in a pane without graphics wrote %q", r.raws)
	}
	if countCells(m, upperHalf) == 0 {
		t.Fatalf("no half blocks:\n%s", screenText(m))
	}
}

func TestInAPaneWhoseQueryGoesUnansweredImagesAreHalfBlocks(t *testing.T) {
	// The server answers the query only while a window that draws images
	// shows the pane: in a plain terminal the pane names itself and
	// answers DA1, and nothing else.
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true, PaneGraphics: true}, 80, 24, nil, truecolorLook)
	if raws := initRaws(t, m); len(raws) != 1 || raws[0] != kittyQuery() {
		t.Fatalf("Init wrote %q in a pane with graphics, want the query alone", raws)
	}
	m.Update(tea.TerminalVersionMsg{Name: paneVersion})
	m.Update(uv.PrimaryDeviceAttributesEvent{62, 22})
	// An OK that comes after DA1 is too late.
	m.Update(kittyOK)
	if m.imgs.kitty.on || m.imgs.kitty.probe != kittyDecided {
		t.Fatalf("a pane whose query went unanswered: %+v", m.imgs.kitty)
	}
	userImages(c, "u1", "Look.", sunset(t))
	feed(m)
	settleImages(t, m)
	if m.imgs.mode != imageHalfRGB {
		t.Fatalf("mode %d in a pane whose query went unanswered", m.imgs.mode)
	}
	_, cmd := m.Update(kittyTickMsg{gen: m.imgs.tickGen})
	if r := runCmds(t, m, cmd, true); len(r.transmits()) != 0 {
		t.Fatalf("a view in a pane whose query went unanswered transmitted %d images", len(r.transmits()))
	}
	if countCells(m, upperHalf) == 0 {
		t.Fatalf("no half blocks:\n%s", screenText(m))
	}
}

// reprobes reports whether cmd, what deviceAttributes returned, is the
// tick of the next probe (kittyReprobeMsg).
func reprobes(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(kittyReprobeMsg)
	return ok
}

func TestInAPaneWithGraphicsTheViewAsksAgainAndFollowsTheWindowsThatShowIt(t *testing.T) {
	old := kittyReprobe
	kittyReprobe = time.Millisecond
	t.Cleanup(func() { kittyReprobe = old })
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModelWith(t, Options{Conv: c, In: strings.NewReader(""), InPane: true, PaneGraphics: true}, 120, 40, nil, truecolorLook)
	initRaws(t, m)
	// A graphics window shows the pane as the view starts: placeholders,
	// and DA1's answer brings the tick of the next probe.
	m.Update(paneAnswers[0])
	m.Update(paneAnswers[1])
	asked := reprobes(m.deviceAttributes())
	if !m.imgs.kitty.on || !asked {
		t.Fatalf("kitty %v, asks again %v; want both", m.imgs.kitty.on, asked)
	}
	userImages(c, "u1", "Where is the sun?", sunset(t))
	feed(m)
	var sent []string
	for p := range m.imgs.loading {
		_, cmd := m.Update(loadImage(p))
		sent = append(sent, runCmds(t, m, cmd, true).transmits()...)
	}
	if len(sent) != 1 || countCells(m, upperHalf) != 0 {
		t.Fatalf("%d transmits, %d half blocks; want one transmit and placeholders", len(sent), countCells(m, upperHalf))
	}
	first := m.imgs.kitty.nextID - 1

	// The window detaches and a plain one opens the pane: the server
	// answers the next query no more, and the view, which keeps its
	// placeholders until DA1 answers, then draws half blocks and frees
	// the image it sent.
	_, cmd := m.Update(kittyReprobeMsg{})
	if r := runCmds(t, m, cmd, true); len(r.raws) != 1 || r.raws[0] != kittyQuery() {
		t.Fatalf("the tick of the next probe wrote %q, want the query", r.raws)
	}
	m.Update(tea.TerminalVersionMsg{Name: paneVersion})
	if m.imgs.mode != imageKitty {
		t.Fatalf("mode %d before DA1 answered, want kitty still", m.imgs.mode)
	}
	_, cmd = m.Update(paneAnswers[2])
	r := runCmds(t, m, cmd, true)
	settleImages(t, m)
	if m.imgs.kitty.on || m.imgs.mode != imageHalfRGB {
		t.Fatalf("kitty %v, mode %d once a plain window shows the pane; want half blocks", m.imgs.kitty.on, m.imgs.mode)
	}
	if countCells(m, upperHalf) == 0 || strings.Contains(screenText(m), string(kitty.Placeholder)) {
		t.Fatalf("the image is not drawn in half blocks:\n%s", screenText(m))
	}
	if len(r.transmits()) != 0 || !slices.Contains(r.raws, kittyFree(first)) {
		t.Fatalf("the change to half blocks wrote %q, want the free of image %d", r.raws, first)
	}
	// The next probe is asked for again: kittyReprobe (shortened here)
	// after the unanswered one.
	m.imgs.kitty.probe = kittyAsked
	if !reprobes(m.deviceAttributes()) {
		t.Fatal("the view stopped asking after an unanswered query")
	}

	// A graphics window shows the pane alone again: placeholders, under a
	// new id, transmitted again.
	_, cmd = m.Update(kittyReprobeMsg{})
	runCmds(t, m, cmd, true)
	sent = nil
	for _, msg := range paneAnswers {
		_, cmd := m.Update(msg)
		sent = append(sent, runCmds(t, m, cmd, true).transmits()...)
	}
	if m.imgs.mode != imageKitty || len(sent) != 1 || !strings.Contains(sent[0], fmt.Sprintf("i=%d,", m.imgs.kitty.nextID-1)) || m.imgs.kitty.nextID-1 == first {
		t.Fatalf("mode %d, transmits %d (next id %d) with a graphics window back; want kitty and one transmit under a new id", m.imgs.mode, len(sent), m.imgs.kitty.nextID)
	}
	if countCells(m, upperHalf) != 0 || !strings.Contains(screenText(m), string(kitty.Placeholder)) {
		t.Fatalf("the image is not drawn with placeholders again:\n%s", screenText(m))
	}

	// Once the view quits it asks no more.
	m.imgs.quit()
	if cmd := m.kittyReprobeTick(); cmd != nil {
		t.Fatal("a view that quits asked again")
	}
}

// A pane that reports a change of its answer is asked on a report, and never
// on a clock.
func TestInAPaneThatReportsChangesTheViewAsksOnAReportOnly(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	o := Options{Conv: c, In: strings.NewReader(""), InPane: true, PaneGraphics: true, PaneReports: true}
	m := newModelWith(t, o, 80, 24, nil, truecolorLook)
	if raws := initRaws(t, m); !slices.Contains(raws, ansi.SetModeLightDark+kittyQuery()) {
		t.Fatalf("the view started with %q, want the mode and the query", raws)
	}
	asks := func(cmd tea.Cmd) bool {
		raws := runCmds(t, m, cmd, true).raws
		return len(raws) == 1 && raws[0] == kittyQuery()
	}
	answer := func(msgs ...tea.Msg) (cmd tea.Cmd) {
		for _, msg := range msgs {
			_, cmd = m.Update(msg)
		}
		return cmd
	}
	// The report of the DECSET comes before the answers: one more query.
	if cmd := answer(uv.DarkColorSchemeEvent{}); cmd != nil {
		t.Fatal("asked again while a query was out")
	}
	if cmd := answer(paneAnswers...); !asks(cmd) {
		t.Fatal("a report during a query was forgotten")
	}
	if cmd := answer(paneAnswers...); cmd != nil || !m.imgs.kitty.on {
		t.Fatalf("after the answers: another command %v, kitty %v; want none and on", cmd != nil, m.imgs.kitty.on)
	}
	// A plain window came: the pane reports, and answers DA1 alone.
	if !asks(answer(uv.LightColorSchemeEvent{})) {
		t.Fatal("a report was not followed by a query")
	}
	if cmd := answer(paneAnswers[2]); cmd != nil || m.imgs.kitty.on {
		t.Fatalf("after DA1 alone: another command %v, kitty %v; want neither", cmd != nil, m.imgs.kitty.on)
	}

	// A view that did not enable the mode takes no report for one.
	o.PaneReports = false
	m = newModelWith(t, o, 80, 24, nil, truecolorLook)
	initRaws(t, m)
	answer(paneAnswers...)
	if cmd := answer(uv.DarkColorSchemeEvent{}); cmd != nil {
		t.Fatal("a report of a pane that reports nothing was followed by a query")
	}
}

func TestOutsideAPaneTheViewAsksOnce(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	for _, o := range []Options{
		{Conv: c, In: strings.NewReader("")},
		{Conv: c, In: strings.NewReader(""), PaneGraphics: true},
	} {
		m := newModelWith(t, o, 80, 24, nil, truecolorLook)
		initRaws(t, m)
		m.Update(kittyOK)
		m.Update(tea.TerminalVersionMsg{Name: kittyVersion})
		asked := reprobes(m.deviceAttributes())
		if !m.imgs.kitty.on {
			t.Fatalf("PaneGraphics %v: kitty off", o.PaneGraphics)
		}
		_, cmd := m.Update(kittyReprobeMsg{})
		if asked || len(runCmds(t, m, cmd, true).raws) != 0 {
			t.Fatalf("a view outside a pane (PaneGraphics %v) asked again", o.PaneGraphics)
		}
	}
}
