package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/testkit"
)

// The frame probe: how long a terminal takes to take in the frames of a
// view. P0 measured the frame build under a pty and the ghostty engine of a
// devtools pane; the frame times directly in Ghostty and kitty windows were
// left for P1, by hand, because no test can open a GUI terminal (section 10
// of docs/ai-plan.md). The results are in docs/ai-p0-results.md, the
// reports they come from in testdata/frames.
//
// The probe stands between the view and the device of its terminal. It
// appends a cursor position query (DSR 6) to every write, and a terminal
// answers that query only once it has parsed every byte before it, so the
// time from the start of a write to its answer is how long the terminal
// took to take in that frame (plus the trip through the kernel's pty both
// ways, a few µs). It does not include drawing the cells to the window,
// which both terminals do on a renderer thread of their own, at most once
// per display refresh. The answers are taken out of the input before the
// view reads it, so the view sees none of them.
//
// By hand, in a window of the terminal under test, from the root of the
// repository:
//
//	go test -c -o /tmp/tui.test ./internal/ai/tui
//	cd internal/ai/tui && LANG=en_US.UTF-8 DEVTOOLS_FRAMES=/tmp/ghostty-120x40.json \
//	    /tmp/tui.test -test.run '^TestFrameTimesInThisTerminal$' -test.v > /tmp/frames.log
//
// The view runs on /dev/tty for ten seconds, streams into the end of a
// transcript of 5,000 items at 200 deltas per second, and then ends as it
// does when its host stops, with every query answered; the report is
// written to the file DEVTOOLS_FRAMES names, and the log, sent to a file
// so that nothing but the view draws on the window, holds the row of the
// results table. A resize of the window during the run, even back to its
// size, or a view that ends before the run (ctrl+c) fails it, and so does
// a run with too few writes or a write left unanswered: then no report is
// written. The reports of frameReports go to testdata/frames.

// envFrames names the report of TestFrameTimesInThisTerminal; unset, the
// test is skipped, because it draws on the terminal it runs in.
const envFrames = "DEVTOOLS_FRAMES"

// positionQuery is the query appended to every write; every terminal
// answers it, and in order.
const positionQuery = "\x1b[6n"

// maxAnswer bounds the bytes of one answer, ESC [ row ; col R, with five
// digits for each number; a longer run is no answer and passes through.
const maxAnswer = 2 + 5 + 1 + 5 + 1

// frameWrite is one write of the view to its terminal.
type frameWrite struct {
	At    time.Time     // when the write started
	Bytes int           // the bytes of the view, without the query
	Write time.Duration // how long the write call took
	Ack   time.Duration // from At to the answer; 0 while none came
}

// frameProbe is the device of a view's terminal with every write timed
// until the terminal answered it. Write runs on bubbletea's renderer and
// Read on its reader, so the record is guarded by mu; held, out and err
// belong to Read alone.
type frameProbe struct {
	dev device
	now func() time.Time

	mu      sync.Mutex
	writes  []frameWrite
	pending []int // the writes waiting for their answer, oldest first
	stopped bool  // writes go out as they are, without a query

	held []byte // the end of the last read, which may begin an answer
	out  []byte // input for the view that did not fit its last buffer
	err  error  // the error of the device, once out is drained
}

var _ device = (*frameProbe)(nil)

func newFrameProbe(dev device, now func() time.Time) *frameProbe {
	return &frameProbe{dev: dev, now: now}
}

func (f *frameProbe) Fd() uintptr  { return f.dev.Fd() }
func (f *frameProbe) Name() string { return f.dev.Name() }

// Write writes p and the query in one call. The write is recorded as
// pending before the call, because a fast terminal answers before the
// call returns: its answer can even be read before the call has taken
// the time of its return, so Ack may be shorter than Write. Once the probe
// is stopped, p goes out as it is and unrecorded.
func (f *frameProbe) Write(p []byte) (int, error) {
	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		return f.dev.Write(p)
	}
	buf := make([]byte, 0, len(p)+len(positionQuery))
	buf = append(append(buf, p...), positionQuery...)
	i := len(f.writes)
	f.pending = append(f.pending, i)
	f.writes = append(f.writes, frameWrite{At: f.now(), Bytes: len(p)})
	f.mu.Unlock()
	_, err := f.dev.Write(buf)
	took := f.now()
	f.mu.Lock()
	f.writes[i].Write = took.Sub(f.writes[i].At)
	f.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Read reads from the device and returns what is not an answer. A read
// that held only answers returns 0 bytes and no error, which bubbletea's
// reader takes as nothing read.
func (f *frameProbe) Read(p []byte) (int, error) {
	if len(f.out) > 0 {
		n := copy(p, f.out)
		f.out = f.out[n:]
		return n, nil
	}
	if f.err != nil {
		return 0, f.err
	}
	buf := make([]byte, max(len(p), maxAnswer))
	n, err := f.dev.Read(buf)
	at := f.now()
	data := append(f.held, buf[:n]...)
	kept, answers, rest := takeAnswers(data, err != nil)
	f.held = slices.Clone(rest)
	f.answered(at, answers)
	m := copy(p, kept)
	f.out = slices.Clone(kept[m:])
	if err != nil && len(f.out) > 0 {
		f.err = err
		return m, nil
	}
	return m, err
}

// answered marks the oldest k pending writes answered at at.
func (f *frameProbe) answered(at time.Time, k int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ; k > 0 && len(f.pending) > 0; k-- {
		i := f.pending[0]
		f.pending = f.pending[1:]
		f.writes[i].Ack = max(at.Sub(f.writes[i].At), 1)
	}
}

// record returns a copy of the writes so far.
func (f *frameProbe) record() []frameWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

// stop makes later writes go out without a query; a write that already
// sent one, or is about to, stays pending until its answer is read.
func (f *frameProbe) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
}

// waiting is the number of queries sent whose answer was not read yet.
func (f *frameProbe) waiting() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending)
}

// takeAnswers takes the answers ESC [ digits ; digits R out of data. It
// returns the other bytes, the number of answers, and the end of data
// that may begin an answer still to be completed by the next read; with
// final set nothing is held back.
func takeAnswers(data []byte, final bool) (kept []byte, answers int, rest []byte) {
	for i := 0; i < len(data); {
		if data[i] == 0x1b {
			switch n := answerAt(data[i:]); {
			case n > 0:
				answers++
				i += n
				continue
			case n < 0 && !final:
				return kept, answers, data[i:]
			}
		}
		kept = append(kept, data[i])
		i++
	}
	return kept, answers, nil
}

// answerAt is the length of the answer at the start of b, which begins
// with ESC: 0 when there is none, -1 when b ends before it could tell.
func answerAt(b []byte) int {
	const (
		bracket = iota
		row
		col
	)
	state, digits := bracket, 0
	for i := 1; i < len(b) && i < maxAnswer; i++ {
		c := b[i]
		switch {
		case state == bracket && c == '[':
			state = row
		case state != bracket && c >= '0' && c <= '9' && digits < 5:
			digits++
		case state == row && c == ';' && digits > 0:
			state, digits = col, 0
		case state == col && c == 'R' && digits > 0:
			return i + 1
		default:
			return 0
		}
	}
	if len(b) < maxAnswer {
		return -1
	}
	return 0
}

// frameRun is what a measurement shows: a transcript of items before a
// message that streams rate deltas per second for length.
type frameRun struct {
	items  int
	rate   int
	length time.Duration
	env    []string
	during func(i int) // a test's hook, run before the i-th delta
}

// terminalRun is the measurement of TestFrameTimesInThisTerminal.
var terminalRun = frameRun{items: 5000, rate: 200, length: 10 * time.Second}

// minFPS is the fewest writes per second of a full measurement: half of
// the 60 frames per second of the view. A terminal that took in fewer in
// time would show as fewer.
const minFPS = 30

// fullMeasurement says why rep is not a full measurement of r, or nil.
func fullMeasurement(rep frameReport, r frameRun) error {
	secs := r.length.Seconds()
	switch {
	case rep.Items != r.items || rep.DeltasPerSecond != r.rate:
		return fmt.Errorf("it measured %d items at %d deltas per second, not %d at %d", rep.Items, rep.DeltasPerSecond, r.items, r.rate)
	case rep.Seconds < 0.9*secs:
		return fmt.Errorf("it lasted %.1fs of %.0fs", rep.Seconds, secs)
	case float64(rep.Writes) < minFPS*secs:
		return fmt.Errorf("it holds %d writes, fewer than %d per second", rep.Writes, minFPS)
	case rep.Answered != rep.Writes:
		return fmt.Errorf("the terminal answered %d of %d writes", rep.Answered, rep.Writes)
	}
	return nil
}

// frameReport is the result of a measurement; the durations are µs.
type frameReport struct {
	Terminal        string  `json:"terminal"`
	Cols            int     `json:"cols"`
	Rows            int     `json:"rows"`
	Items           int     `json:"items"`
	DeltasPerSecond int     `json:"deltas_per_second"`
	Seconds         float64 `json:"seconds"`
	Writes          int     `json:"writes"`
	Answered        int     `json:"answered"`
	BytesMean       int     `json:"bytes_mean"`
	BytesP95        int     `json:"bytes_p95"`
	WriteP50        int64   `json:"write_us_p50"`
	WriteP95        int64   `json:"write_us_p95"`
	WriteMax        int64   `json:"write_us_max"`
	AckP50          int64   `json:"answer_us_p50"`
	AckP95          int64   `json:"answer_us_p95"`
	AckP99          int64   `json:"answer_us_p99"`
	AckMax          int64   `json:"answer_us_max"`
	CPU             float64 `json:"cpu_percent"`
}

// streamWords are the tokens of the streaming message; "quokka" is in no
// item of the transcript, so a test finds the stream on the screen by it.
var streamWords = []string{"the", "parser", "reads", "quokka", "tokens", "once", "and", "keeps", "positions", "for", "errors", "`lex`", "**fast**", "日本語", "🙂"}

// frameTranscript is a deterministic transcript of n items, mixed as a
// long session is: messages of the user, answers in markdown with
// headings, lists, code blocks, inline code, links, accents, CJK and
// emoji, and commands with their output.
func frameTranscript(n int) []harness.Item {
	rng := rand.New(rand.NewPCG(1, 2))
	words := []string{"config", "the", "include", "résumé", "parser", "line", "token", "`path`", "**bold**", "[spec](https://example.com/spec)", "中文", "🚀", "error", "cache", "width"}
	sentence := func(k int) string {
		var b strings.Builder
		for i := range k {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(words[rng.IntN(len(words))])
		}
		return b.String() + "."
	}
	items := make([]harness.Item, 0, n)
	for i := range n {
		id := "i" + strconv.Itoa(i)
		turn := "t" + strconv.Itoa(i/4)
		switch i % 4 {
		case 0:
			items = append(items, harness.Item{ID: id, Turn: turn, Type: harness.ItemUser, State: harness.ItemDone, Text: sentence(8 + rng.IntN(12))})
		case 1:
			text := "## " + sentence(3) + "\n\n" + sentence(20+rng.IntN(30)) + "\n\n- " + sentence(6) + "\n- " + sentence(9) + "\n"
			items = append(items, harness.Item{ID: id, Turn: turn, Type: harness.ItemAgent, State: harness.ItemDone, Text: text})
		case 2:
			code := 0
			out := strings.Repeat("ok  \tdevtools/internal/"+words[rng.IntN(len(words))]+"\t0.21s\n", 1+rng.IntN(4))
			items = append(items, harness.Item{ID: id, Turn: turn, Type: harness.ItemCommand, State: harness.ItemDone, Command: "go test ./...", Cwd: "/src", Output: out, ExitCode: &code})
		default:
			text := sentence(15) + "\n\n```go\nfunc parse(src string) (*Node, error) {\n\ttoks := lex(src)\n\treturn build(toks)\n}\n```\n\n" + sentence(10)
			items = append(items, harness.Item{ID: id, Turn: turn, Type: harness.ItemAgent, State: harness.ItemDone, Text: text})
		}
	}
	return items
}

// measureFrames runs a view on dev through a probe while a message
// streams at the end of a long transcript, and reports the writes of the
// stream; record is every write of the probe. The view must run, and the
// terminal keep its size, from the first delta to the last.
//
// The view is ended as a host's end ends it, never by its context: the
// probe stops querying, the view's reader takes the answers of the queries
// already sent, and then the conversation ends, upon which the view quits
// (Options.quitAtEnd: a view of its own stays once its conversation has
// ended, and no key could reach it through a terminal the test does not
// own). bubbletea stops reading input before its last writes (the last frame,
// leaving the alternate screen), so a query among them would leave its
// answer to the next reader of the terminal, the shell; and canceling the
// context takes bubbletea's kill path, which closes the reader of the
// input while its loop may still use it. The context is canceled only when
// the view does not end within 10s.
func measureFrames(dev device, r frameRun) (rep frameReport, record []frameWrite, err error) {
	st := fakeState(harness.Claude)
	st.Status, st.Turn = conv.Working, "stream"
	st.Items = append(frameTranscript(r.items-1), harness.Item{ID: "stream", Turn: "stream", Type: harness.ItemAgent, State: harness.ItemRunning})
	c := aitest.NewConversation(st)
	probe := newFrameProbe(dev, time.Now)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type exit struct {
		res Result
		err error
	}
	done := make(chan exit, 1)
	go func() {
		res, err := Run(ctx, Options{Conv: c, In: probe, Out: probe, Env: r.env, Place: "devtools/feature-ai", quitAtEnd: true})
		done <- exit{res, err}
	}()
	var exited *exit
	ended := func() bool {
		if exited == nil {
			select {
			case x := <-done:
				exited = &x
			default:
			}
		}
		return exited != nil
	}
	// end ends the view and says what went wrong on the way.
	end := func() error {
		probe.stop()
		deadline := time.Now().Add(10 * time.Second)
		for probe.waiting() > 0 && !ended() {
			if time.Now().After(deadline) {
				return fmt.Errorf("the terminal left %d queries unanswered for 10s", probe.waiting())
			}
			time.Sleep(time.Millisecond)
		}
		if ended() {
			return fmt.Errorf("the view ended before the measurement did, with %+v, %v", exited.res, exited.err)
		}
		c.End()
		select {
		case x := <-done:
			exited = &x
		case <-time.After(10 * time.Second):
			return errors.New("the view did not end within 10s of its conversation")
		}
		if x := exited; x.err != nil || !x.res.Ended || x.res.Gone {
			return fmt.Errorf("the end of the conversation ended the view with %+v, %v", x.res, x.err)
		}
		return nil
	}
	fail := func(err error) (frameReport, []frameWrite, error) {
		return frameReport{}, probe.record(), errors.Join(err, end())
	}

	// The first frames and the queries of bubbletea settle.
	deadline := time.Now().Add(10 * time.Second)
	for answeredWrites(probe.record()) == 0 {
		if ended() || time.Now().After(deadline) {
			return fail(errors.New("the terminal answered no write within 10s"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond)

	cols, rows, err := term.GetSize(dev.Fd())
	if err != nil {
		return fail(err)
	}
	resized := func() error {
		c, r, err := term.GetSize(dev.Fd())
		if err != nil || c != cols || r != rows {
			return fmt.Errorf("the terminal went from %dx%d to %dx%d (%v) during the measurement", cols, rows, c, r, err)
		}
		return nil
	}
	cpu0, start := cpuTime(), time.Now()
	tick := time.NewTicker(time.Second / time.Duration(r.rate))
	defer tick.Stop()
	for i := 0; time.Since(start) < r.length; i++ {
		<-tick.C
		if ended() {
			return fail(fmt.Errorf("the view ended %v into the measurement", time.Since(start).Round(time.Millisecond)))
		}
		if r.during != nil {
			r.during(i)
		}
		if err := resized(); err != nil {
			return fail(err)
		}
		tok := streamWords[i%len(streamWords)] + " "
		switch {
		case i%400 == 399:
			tok = "\n```\n\n"
		case i%400 == 199:
			tok = "\n\n```go\n"
		case i%12 == 11:
			tok = "\n"
		}
		delta(c, "stream", tok)
	}
	tick.Stop()
	stop := time.Now()
	cpu := cpuTime() - cpu0
	// The answers of the last frames arrive as the view ends.
	if err := end(); err != nil {
		return frameReport{}, probe.record(), err
	}
	if err := resized(); err != nil {
		return frameReport{}, probe.record(), err
	}

	record = probe.record()
	var writes []frameWrite
	for _, w := range record {
		if !w.At.Before(start) && w.At.Before(stop) {
			writes = append(writes, w)
		}
	}
	rep = summarize(writes)
	rep.Items, rep.DeltasPerSecond = r.items, r.rate
	rep.Seconds = stop.Sub(start).Seconds()
	rep.CPU = 100 * cpu.Seconds() / rep.Seconds
	rep.Cols, rep.Rows = cols, rows
	rep.Terminal = terminalName(r.env)
	return rep, record, nil
}

// answeredWrites is the number of writes the terminal answered.
func answeredWrites(writes []frameWrite) int {
	n := 0
	for _, w := range writes {
		if w.Ack > 0 {
			n++
		}
	}
	return n
}

// cpuTime is the user and system time of the process so far.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// terminalName is the terminal as its environment names it:
// TERM_PROGRAM and its version, else TERM.
func terminalName(env []string) string {
	vars := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	if p := vars["TERM_PROGRAM"]; p != "" {
		return strings.TrimSpace(p + " " + vars["TERM_PROGRAM_VERSION"])
	}
	return vars["TERM"]
}

// summarize computes the counts and percentiles of writes.
func summarize(writes []frameWrite) frameReport {
	var bytes, took, acks []int64
	var sum int64
	for _, w := range writes {
		bytes = append(bytes, int64(w.Bytes))
		sum += int64(w.Bytes)
		took = append(took, w.Write.Microseconds())
		if w.Ack > 0 {
			acks = append(acks, w.Ack.Microseconds())
		}
	}
	rep := frameReport{Writes: len(writes), Answered: len(acks)}
	if len(writes) > 0 {
		rep.BytesMean = int(sum / int64(len(writes)))
	}
	rep.BytesP95 = int(percentile(bytes, 95))
	rep.WriteP50, rep.WriteP95, rep.WriteMax = percentile(took, 50), percentile(took, 95), percentile(took, 100)
	rep.AckP50, rep.AckP95, rep.AckP99, rep.AckMax = percentile(acks, 50), percentile(acks, 95), percentile(acks, 99), percentile(acks, 100)
	return rep
}

// percentile is the p-th percentile of xs by the nearest rank; 0 of none.
func percentile(xs []int64, p int) int64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	i := (p*len(s) + 99) / 100
	return s[min(max(i, 1), len(s))-1]
}

// resultsRow is the row of a report in the table of docs/ai-p0-results.md.
func resultsRow(name string, r frameReport) string {
	return fmt.Sprintf("| %s | %s | %dx%d | %s (%.1f/s) | %s (%s) | %s / %s / %s | %s / %s / %s / %s | %.0f %% |",
		name, r.Terminal, r.Cols, r.Rows, thousands(int64(r.Writes)), float64(r.Writes)/r.Seconds,
		thousands(int64(r.BytesMean)), thousands(int64(r.BytesP95)),
		thousands(r.WriteP50), thousands(r.WriteP95), thousands(r.WriteMax),
		thousands(r.AckP50), thousands(r.AckP95), thousands(r.AckP99), thousands(r.AckMax), r.CPU)
}

// thousands writes n with a comma between each group of three digits.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// fakeDevice is a device whose reads come from a script and whose writes
// are kept.
type fakeDevice struct {
	reads  []string
	err    error  // after the script
	before func() // runs before each read, to move the clock
	during func() // runs inside each write, once its bytes are kept
	wrote  strings.Builder
}

func (d *fakeDevice) Fd() uintptr  { return ^uintptr(0) }
func (d *fakeDevice) Name() string { return "fake" }
func (d *fakeDevice) Write(p []byte) (int, error) {
	d.wrote.Write(p)
	if d.during != nil {
		d.during()
	}
	return len(p), nil
}

func (d *fakeDevice) Read(p []byte) (int, error) {
	if d.before != nil {
		d.before()
	}
	if len(d.reads) == 0 {
		return 0, d.err
	}
	n := copy(p, d.reads[0])
	d.reads = d.reads[1:]
	return n, nil
}

// readAll reads r to its error and returns what it read.
func readAll(t *testing.T, r io.Reader) (string, error) {
	t.Helper()
	var b strings.Builder
	buf := make([]byte, 64)
	for range 100 {
		n, err := r.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String(), err
		}
	}
	t.Fatal("the reader never ended")
	return "", nil
}

func TestTheFrameProbeTimesEveryWriteUntilTheTerminalAnswersAndHidesTheAnswers(t *testing.T) {
	clk := newClock()
	start := clk.now()
	dev := &fakeDevice{
		// The first answer is split after ESC [ 1, a key whose sequence
		// looks alike (ctrl+up) and a lone ESC pass through, and the
		// second answer is a read of its own.
		reads:  []string{"a\x1b[1", ";1Rb\x1b[1;5A", "\x1b[12;80R", "\x1b"},
		err:    io.EOF,
		before: func() { clk.advance(2 * time.Millisecond) },
	}
	probe := newFrameProbe(dev, clk.now)
	for _, frame := range []string{"frame one", "frame two"} {
		if n, err := probe.Write([]byte(frame)); n != len(frame) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", frame, n, err)
		}
		clk.advance(time.Millisecond)
	}
	if got, want := dev.wrote.String(), "frame one\x1b[6nframe two\x1b[6n"; got != want {
		t.Fatalf("the terminal got %q, want %q", got, want)
	}
	got, err := readAll(t, probe)
	if got != "ab\x1b[1;5A\x1b" || err != io.EOF {
		t.Fatalf("the view read %q, %v; want the keys without the answers, then EOF", got, err)
	}
	w := probe.record()
	// Writes at 0 and 1 ms; reads at 4, 6, 8 and 10 ms. The first answer
	// completes in the read at 6 ms, the second is the read at 8 ms.
	if len(w) != 2 || !w[0].At.Equal(start) || w[0].Ack != 6*time.Millisecond || w[1].Ack != 7*time.Millisecond {
		t.Fatalf("the record is %+v, want answers after 6 and 7 ms", w)
	}
	if w[0].Bytes != len("frame one") {
		t.Fatalf("the record counts %d bytes, want the frame's own %d", w[0].Bytes, len("frame one"))
	}
}

func TestAnAnswerIsOnlyEscBracketRowSemicolonColumnR(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{
		{"\x1b[1;1R", 6},
		{"\x1b[24;180Rx", 9},
		{"\x1b[1;5A", 0},         // ctrl+up
		{"\x1b[;1R", 0},          // no row
		{"\x1b[1;R", 0},          // no column
		{"\x1b[123456;1R", 0},    // a row longer than five digits
		{"\x1bO", 0},             // SS3
		{"\x1b[12", -1},          // may still become one
		{"\x1b", -1},             // the same
		{"\x1b[12;3", -1},        // the same
		{"\x1b[12345;12345", -1}, // one byte short of the bound
	} {
		if got := answerAt([]byte(c.in)); got != c.want {
			t.Errorf("answerAt(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestAnAnswerReadBeforeItsWriteReturnsIsTimedFromTheStartOfTheWrite(t *testing.T) {
	// The terminal answers as soon as the kernel hands it the query, and
	// the view's reader can take the answer before the writer has taken
	// the time of its return: the answer is then shorter than the write.
	clk := newClock()
	dev := &fakeDevice{reads: []string{"\x1b[1;1R"}, err: io.EOF}
	probe := newFrameProbe(dev, clk.now)
	var read string
	dev.during = func() {
		clk.advance(time.Millisecond)
		var err error
		if read, err = readAll(t, probe); err != io.EOF {
			t.Errorf("the reader ended with %v", err)
		}
		clk.advance(2 * time.Millisecond)
	}
	if _, err := probe.Write([]byte("frame")); err != nil {
		t.Fatal(err)
	}
	if read != "" {
		t.Fatalf("the view read %q, want nothing but the answer, taken out", read)
	}
	if w := probe.record(); len(w) != 1 || w[0].Ack != time.Millisecond || w[0].Write != 3*time.Millisecond {
		t.Fatalf("the record is %+v, want an answer after 1 ms of a write of 3 ms", w)
	}
}

func TestAStoppedFrameProbeWritesWithoutAQueryAndWaitsForTheAnswersSent(t *testing.T) {
	dev := &fakeDevice{reads: []string{"\x1b[1;1R"}, err: io.EOF}
	probe := newFrameProbe(dev, time.Now)
	probe.Write([]byte("frame"))
	probe.stop()
	probe.Write([]byte("\x1b[?1049l"))
	if got, want := dev.wrote.String(), "frame\x1b[6n\x1b[?1049l"; got != want {
		t.Fatalf("the terminal got %q, want %q", got, want)
	}
	if n := probe.waiting(); n != 1 {
		t.Fatalf("%d queries wait for their answer, want the one sent before the stop", n)
	}
	readAll(t, probe)
	if n := probe.waiting(); n != 0 || len(probe.record()) != 1 {
		t.Fatalf("%d queries wait after the answer, and the record is %+v", n, probe.record())
	}
}

// ptyTerminal is the test as the terminal of a pty: it answers every
// query at once, as a terminal answers it once it parsed the frame before
// it, and keeps the output.
type ptyTerminal struct {
	out     lockedBuffer
	mu      sync.Mutex
	queries int // the queries it answered
}

func newPTYTerminal(master *os.File) *ptyTerminal {
	pt := &ptyTerminal{}
	go func() {
		buf := make([]byte, 32<<10)
		var tail string
		for {
			n, err := master.Read(buf)
			if err != nil {
				return
			}
			pt.out.Write(buf[:n])
			s := tail + string(buf[:n])
			k := strings.Count(s, positionQuery)
			for range k {
				master.WriteString("\x1b[30;100R")
			}
			pt.mu.Lock()
			pt.queries += k
			pt.mu.Unlock()
			tail = s[max(0, len(s)-len(positionQuery)+1):]
			if strings.HasSuffix(s, positionQuery) {
				tail = ""
			}
		}
	}()
	return pt
}

func (pt *ptyTerminal) answered() int {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return pt.queries
}

var ptyEnv = []string{"TERM=xterm-256color", "LANG=en_US.UTF-8"}

func TestTheFrameProbeMeasuresTheViewStreamingOnAPty(t *testing.T) {
	master, slave := testkit.OpenPTY(t, 100, 30)
	pt := newPTYTerminal(master)
	rep, record, err := measureFrames(slave, frameRun{items: 300, rate: 200, length: time.Second, env: ptyEnv})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Writes < 5 {
		t.Fatalf("a second of streaming made %d writes, want at least 5: %+v", rep.Writes, rep)
	}
	if rep.Answered != rep.Writes {
		t.Fatalf("the terminal answered %d of %d writes", rep.Answered, rep.Writes)
	}
	if rep.Cols != 100 || rep.Rows != 30 || rep.AckP50 <= 0 || rep.AckMax < rep.AckP50 || rep.BytesMean <= 0 {
		t.Fatalf("the report is %+v", rep)
	}
	if !strings.Contains(pt.out.String(), "quokka") {
		t.Fatal("the stream never reached the screen")
	}
	// The view has left the alternate screen. Every query the terminal
	// got, the last writes included, had its answer taken by the view's
	// reader: none is left for the next reader of the terminal.
	waitOutput(t, &pt.out, 0, "\x1b[?1049l")
	time.Sleep(100 * time.Millisecond)
	if got, want := pt.answered(), answeredWrites(record); got != want || want != len(record) {
		t.Fatalf("the terminal answered %d queries, the view's reader took %d answers of %d writes", got, want, len(record))
	}
	row := resultsRow("pty", rep)
	t.Logf("%s", row)
	if !strings.HasPrefix(row, "| pty | xterm-256color | 100x30 | ") {
		t.Fatalf("the row of the results is %q", row)
	}
}

func TestAMeasurementFailsWhenTheViewEndsDuringIt(t *testing.T) {
	master, slave := testkit.OpenPTY(t, 100, 30)
	newPTYTerminal(master)
	run := frameRun{items: 300, rate: 200, length: 10 * time.Second, env: ptyEnv, during: func(i int) {
		if i == 40 {
			master.WriteString("\x04") // ctrl+d on the empty draft quits the view
		}
	}}
	start := time.Now()
	_, _, err := measureFrames(slave, run)
	if err == nil || !strings.Contains(err.Error(), "the view ended") {
		t.Fatalf("a view that quit at the 40th delta was measured with %v", err)
	}
	if took := time.Since(start); took > run.length/2 {
		t.Fatalf("the measurement went on for %v after the view ended", took)
	}
}

func TestAMeasurementFailsWhenTheTerminalIsResizedAndBackDuringIt(t *testing.T) {
	master, slave := testkit.OpenPTY(t, 100, 30)
	newPTYTerminal(master)
	run := frameRun{items: 300, rate: 200, length: time.Second, env: ptyEnv, during: func(i int) {
		switch i {
		case 40:
			pty.Setsize(master, &pty.Winsize{Cols: 80, Rows: 24})
		case 41:
			pty.Setsize(master, &pty.Winsize{Cols: 100, Rows: 30})
		}
	}}
	_, _, err := measureFrames(slave, run)
	if err == nil || !strings.Contains(err.Error(), "from 100x30 to 80x24") {
		t.Fatalf("a terminal resized and back during the measurement was measured with %v", err)
	}
}

func TestOnlyAFullMeasurementIsAReport(t *testing.T) {
	full := frameReport{Items: 5000, DeltasPerSecond: 200, Seconds: 10, Writes: 590, Answered: 590}
	if err := fullMeasurement(full, terminalRun); err != nil {
		t.Fatalf("a full measurement was refused: %v", err)
	}
	for name, change := range map[string]func(*frameReport){
		"cut short":       func(r *frameReport) { r.Seconds, r.Writes, r.Answered = 2, 118, 118 },
		"few writes":      func(r *frameReport) { r.Writes, r.Answered = 85, 85 },
		"missing answers": func(r *frameReport) { r.Answered = 583 },
		"other items":     func(r *frameReport) { r.Items = 300 },
	} {
		rep := full
		change(&rep)
		if fullMeasurement(rep, terminalRun) == nil {
			t.Errorf("a measurement %s passed: %+v", name, rep)
		}
	}
}

func TestFrameTimesInThisTerminal(t *testing.T) {
	path := os.Getenv(envFrames)
	if path == "" {
		t.Skipf("%s=<report.json> measures the frame times of the terminal the test runs in", envFrames)
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	run := terminalRun
	run.env = os.Environ()
	rep, _, err := measureFrames(tty, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := fullMeasurement(rep, run); err != nil {
		t.Fatalf("no report written: %v: %+v", err, rep)
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", data)
	t.Logf("%s", resultsRow(strings.TrimSuffix(filepath.Base(path), ".json"), rep))
}

// frameReports are the reports measured by hand, by terminal and size;
// docs/ai-p0-results.md quotes the row of each.
var frameReports = []string{"ghostty-120x40", "ghostty-240x70", "kitty-120x40", "kitty-240x70"}

func TestTheFrameTimesOfGhosttyAndKittyAreRecordedInTheResults(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ai-p0-results.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range frameReports {
		data, err := os.ReadFile(filepath.Join("testdata", "frames", name+".json"))
		if err != nil {
			t.Fatalf("no report of %s: %v", name, err)
		}
		var rep frameReport
		if err := json.Unmarshal(data, &rep); err != nil {
			t.Fatalf("the report of %s: %v", name, err)
		}
		if err := fullMeasurement(rep, terminalRun); err != nil {
			t.Errorf("the report of %s is no full measurement: %v: %+v", name, err, rep)
		}
		if row := resultsRow(name, rep); !strings.Contains(string(doc), row) {
			t.Errorf("docs/ai-p0-results.md does not quote the report of %s:\n%s", name, row)
		}
	}
}
