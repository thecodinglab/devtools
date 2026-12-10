package aitest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// Replay is a harness.Spawner that plays transcripts instead of starting
// processes: the n-th Start plays the n-th transcript. Its Pipe writes the
// transcript's < lines to the driver until the next > line, then waits for
// the driver to write a line that matches it (Binder.Match) before it goes
// on. A line the driver writes that the transcript does not expect fails
// the test and breaks the pipe, so the driver sees its harness end. The
// driver may write a client line before the harness lines above it are
// played, as a real harness's stdin takes it, except past a barrier
// directive, which holds the next client line back until every line
// above the barrier has been written.
//
// A codec test drives the Session from the transcript: Next tells it which
// client line comes next once the harness lines before it are read, and so
// which call to make (a user message: Send; an interrupt control_request:
// Interrupt; a can_use_tool response: Answer).
type Replay struct {
	t     testing.TB
	mu    sync.Mutex
	trs   []*Transcript
	pipes []*Pipe
}

var _ harness.Spawner = (*Replay)(nil)

// NewReplay returns a Replay of the transcripts. When the test ends, every
// pipe still playing is killed, and one whose driver never wrote every
// expected line fails the test, unless the test failed already or killed
// the pipe itself.
func NewReplay(t testing.TB, trs ...*Transcript) *Replay {
	r := &Replay{t: t, trs: trs}
	t.Cleanup(func() {
		r.mu.Lock()
		pipes := append([]*Pipe(nil), r.pipes...)
		r.mu.Unlock()
		for _, p := range pipes {
			p.finish()
		}
	})
	return r
}

// Start plays the next transcript. It fails, and fails the test, when every
// transcript has been started.
func (r *Replay) Start(ctx context.Context, argv, env []string, dir string) (harness.Pipe, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(r.pipes) == len(r.trs) {
		r.t.Errorf("aitest: start %d of a replay of %d transcripts: %q", len(r.pipes)+1, len(r.trs), argv)
		return nil, fmt.Errorf("aitest: no transcript left to replay")
	}
	p := newPipe(r.t, r.trs[len(r.pipes)], 4000+10*len(r.pipes), argv, env, dir)
	r.pipes = append(r.pipes, p)
	go p.play()
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				p.Kill()
			case <-p.done:
			}
		}()
	}
	return p, nil
}

// Pipes returns the pipes started so far, in order.
func (r *Replay) Pipes() []*Pipe {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*Pipe(nil), r.pipes...)
}

// Last returns the pipe started last, or nil before the first Start.
func (r *Replay) Last() *Pipe {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pipes) == 0 {
		return nil
	}
	return r.pipes[len(r.pipes)-1]
}

// Next waits for the next expected client line of the pipe started last;
// see Pipe.Next. It waits for the first Start too.
func (r *Replay) Next(ctx context.Context) (Line, error) {
	for {
		if p := r.Last(); p != nil {
			return p.Next(ctx)
		}
		select {
		case <-ctx.Done():
			return Line{}, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// ErrBroken is what the pipe's ends return once a client line did not
// match: the harness has ended as far as the driver can tell.
var ErrBroken = errors.New("aitest: the replay stopped at a line the transcript does not expect")

// Pipe is one played transcript, a harness.Pipe.
type Pipe struct {
	t    testing.TB
	tr   *Transcript
	pid  int
	argv []string
	env  []string
	dir  string
	done chan struct{} // closed when play has returned
	stop chan struct{} // closed by Kill and when the pipe breaks; see stopLocked

	mu        sync.Mutex
	cond      *sync.Cond
	bind      *Binder
	out, err  bytes.Buffer // written by play, not yet read
	outEOF    bool         // play has written every < line
	at        int          // the index of the line play is at: every line before it is played
	next      int          // the index of the next client line to match
	partial   []byte       // what the client wrote after its last newline
	wrote     []string     // every client line, as written
	stdinShut bool
	readShut  bool
	killed    bool
	broken    bool
	stopped   bool // stop is closed
	reported  bool // the remaining client lines were reported
	stderrR   *stderrReader
}

var _ harness.Pipe = (*Pipe)(nil)

func newPipe(t testing.TB, tr *Transcript, pid int, argv, env []string, dir string) *Pipe {
	p := &Pipe{
		t: t, tr: tr, pid: pid,
		argv: append([]string(nil), argv...), env: append([]string(nil), env...), dir: dir,
		done: make(chan struct{}), stop: make(chan struct{}),
		bind: NewBinder(),
	}
	p.cond = sync.NewCond(&p.mu)
	p.next = p.nextClient(0)
	p.stderrR = &stderrReader{p}
	return p
}

// nextClient returns the index of the first client line at or after i, or
// len(lines).
func (p *Pipe) nextClient(i int) int {
	for i < len(p.tr.Lines) && p.tr.Lines[i].Kind != Client {
		i++
	}
	return i
}

// Argv, Env and Dir return what Start was given.
func (p *Pipe) Argv() []string { return p.argv }
func (p *Pipe) Env() []string  { return p.env }
func (p *Pipe) Dir() string    { return p.dir }

// Transcript returns the transcript the pipe plays.
func (p *Pipe) Transcript() *Transcript { return p.tr }

// Written returns every line the client wrote, as it wrote them.
func (p *Pipe) Written() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.wrote...)
}

// Bound returns the value a normalized id of the transcript is bound to so
// far, as Binder.Bound does.
func (p *Pipe) Bound(id string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bind.Bound(id)
}

// Next waits until the pipe has reached the next client line it expects
// and the driver has read every harness line before it, and returns that
// line with the ids bound so far replaced. It returns io.EOF when no
// client line is left, and ErrBroken when the pipe has stopped.
func (p *Pipe) Next(ctx context.Context) (Line, error) {
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return Line{}, err
		}
		if p.broken || p.killed {
			return Line{}, ErrBroken
		}
		if p.next >= len(p.tr.Lines) {
			return Line{}, io.EOF
		}
		if p.at >= p.next && p.out.Len() == 0 {
			l := p.tr.Lines[p.next]
			l.Text = p.bind.SubstituteText(l.Text)
			return l, nil
		}
		p.cond.Wait()
	}
}

// play walks the transcript: it writes < lines and stderr, keeps the pace,
// and waits at each > line until the client has written it and at an eof
// directive until the client has closed stdin.
func (p *Pipe) play() {
	defer close(p.done)
	defer func() {
		p.mu.Lock()
		p.outEOF = true
		p.cond.Broadcast()
		p.mu.Unlock()
	}()
	var pace time.Duration
	for i, l := range p.tr.Lines {
		p.mu.Lock()
		p.at = i
		p.cond.Broadcast()
		p.mu.Unlock()
		switch l.Kind {
		case Pace:
			pace = l.Delay
		case Pause:
			if !p.sleep(l.Delay) {
				return
			}
		case Harness:
			if !p.sleep(pace) {
				return
			}
			p.mu.Lock()
			line, err := p.bind.Substitute([]byte(l.Text))
			if err != nil {
				p.mu.Unlock()
				p.fail("%s:%d: the harness line cannot take the client's ids: %v", p.tr.Name, l.N, err)
				return
			}
			if !p.readShut {
				p.out.Write(line)
				p.out.WriteByte('\n')
			}
			p.at = i + 1 // written, so a barrier right after it is passed
			p.cond.Broadcast()
			p.mu.Unlock()
		case Stderr:
			p.mu.Lock()
			p.err.WriteString(l.Text + "\n")
			p.cond.Broadcast()
			p.mu.Unlock()
		case Client, EOF:
			p.mu.Lock()
			for !p.broken && !p.killed && (l.Kind == Client && p.next <= i || l.Kind == EOF && !p.stdinShut) {
				p.cond.Wait()
			}
			stop := p.broken || p.killed
			p.mu.Unlock()
			if stop {
				return
			}
		}
	}
	p.mu.Lock()
	p.at = len(p.tr.Lines)
	p.mu.Unlock()
}

// sleep waits d, or less when the pipe is killed or breaks; it reports
// whether to go on.
func (p *Pipe) sleep(d time.Duration) bool {
	if d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-p.stop:
			return false
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.broken && !p.killed
}

// fail fails the test and breaks the pipe. The lock is not held.
func (p *Pipe) fail(format string, args ...any) {
	p.t.Errorf("aitest: "+format, args...)
	p.mu.Lock()
	p.breakLocked()
	p.mu.Unlock()
}

// breakLocked breaks the pipe: the harness has ended for the driver.
func (p *Pipe) breakLocked() {
	p.broken = true
	p.stopLocked()
}

// stopLocked wakes play from a pace or a pause, and every reader and
// waiter, once the pipe is broken or killed.
func (p *Pipe) stopLocked() {
	if !p.stopped {
		p.stopped = true
		close(p.stop)
	}
	p.cond.Broadcast()
}

// Read reads the harness's stdout.
func (p *Pipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.out.Len() == 0 && !p.outEOF && !p.broken && !p.killed && !p.readShut {
		p.cond.Wait()
	}
	if p.out.Len() > 0 && !p.readShut {
		n, _ := p.out.Read(b)
		p.cond.Broadcast()
		return n, nil
	}
	if p.broken {
		return 0, ErrBroken
	}
	if p.readShut {
		return 0, io.ErrClosedPipe
	}
	return 0, io.EOF
}

// Write takes what the client writes to stdin; every complete line is
// matched against the next client line of the transcript.
func (p *Pipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	if p.broken {
		p.mu.Unlock()
		return 0, ErrBroken
	}
	if p.stdinShut || p.killed {
		p.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	p.partial = append(p.partial, b...)
	var failure string
	for failure == "" {
		i := bytes.IndexByte(p.partial, '\n')
		if i < 0 {
			break
		}
		got := string(bytes.TrimSuffix(p.partial[:i], []byte{'\r'}))
		p.partial = p.partial[i+1:]
		p.wrote = append(p.wrote, got)
		failure = p.matchLocked(got)
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	if failure != "" {
		p.fail("%s", failure)
		return 0, ErrBroken
	}
	return len(b), nil
}

// matchLocked matches one client line; it returns the failure, or "".
func (p *Pipe) matchLocked(got string) string {
	// An eof directive since the last client line means stdin should be
	// closed by now; a barrier not yet reached, that the line is early.
	for j := min(p.next, len(p.tr.Lines)) - 1; j >= 0 && p.tr.Lines[j].Kind != Client; j-- {
		switch p.tr.Lines[j].Kind {
		case EOF:
			return fmt.Sprintf("%s:%d: the client wrote after it should have closed stdin:\n  got  %s", p.tr.Name, p.tr.Lines[j].N, got)
		case Barrier:
			if p.at < j {
				return fmt.Sprintf("%s:%d: the client wrote line %d before the harness reached the barrier:\n  got  %s",
					p.tr.Name, p.tr.Lines[j].N, p.tr.Lines[p.next].N, got)
			}
		}
	}
	if p.next >= len(p.tr.Lines) {
		return fmt.Sprintf("%s: the client wrote a line after the last one the transcript expects:\n  got  %s", p.tr.Name, got)
	}
	want := p.tr.Lines[p.next]
	if err := p.bind.Match([]byte(want.Text), []byte(got)); err != nil {
		return fmt.Sprintf("%s:%d: the client wrote a line the transcript does not expect: %v\n  want %s\n  got  %s",
			p.tr.Name, want.N, err, p.bind.SubstituteText(want.Text), got)
	}
	p.next = p.nextClient(p.next + 1)
	return ""
}

// CloseWrite closes stdin. A client that closes it while the transcript
// still expects lines from it, or after a line it did not end with a
// newline, fails the test and breaks the pipe, so that a driver waiting
// for its harness to end is not left waiting.
func (p *Pipe) CloseWrite() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stdinShut {
		return nil
	}
	p.stdinShut = true
	switch {
	case p.broken || p.killed:
	case len(p.partial) > 0:
		p.t.Errorf("aitest: %s: the client closed stdin after a line without a newline:\n  got  %s", p.tr.Name, p.partial)
		p.wrote = append(p.wrote, string(p.partial))
		p.partial = nil
		p.breakLocked()
	case p.next < len(p.tr.Lines):
		p.reportLocked("closed stdin")
		p.breakLocked()
	}
	p.cond.Broadcast()
	return nil
}

// reportLocked fails the test for the client lines never written.
func (p *Pipe) reportLocked(why string) {
	if p.reported {
		return
	}
	p.reported = true
	l := p.tr.Lines[p.next]
	n := 0
	for _, x := range p.tr.Lines[p.next:] {
		if x.Kind == Client {
			n++
		}
	}
	p.t.Errorf("aitest: %s: the client %s with %d expected lines unwritten, the first at line %d:\n  want %s",
		p.tr.Name, why, n, l.N, p.bind.SubstituteText(l.Text))
}

// Close closes stdin and stops reading stdout.
func (p *Pipe) Close() error {
	p.CloseWrite()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readShut = true
	p.out.Reset()
	p.cond.Broadcast()
	return nil
}

// Stderr returns the reader of the stderr lines of the transcript.
func (p *Pipe) Stderr() io.Reader { return p.stderrR }

type stderrReader struct{ p *Pipe }

func (r *stderrReader) Read(b []byte) (int, error) {
	p := r.p
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.err.Len() == 0 && !p.outEOF {
		p.cond.Wait()
	}
	if p.err.Len() > 0 {
		return p.err.Read(b)
	}
	return 0, io.EOF
}

// Pid returns 4000, 4010 and so on, by the order of Start.
func (p *Pipe) Pid() int { return p.pid }

// Wait waits for the transcript to end, or for Kill, and for stdout to be
// read. It returns nil for exit code 0 and *harness.ExitError otherwise.
func (p *Pipe) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.out.Len() > 0 && !p.readShut && !p.killed && !p.broken {
		p.cond.Wait()
	}
	switch {
	case p.killed:
		return &harness.ExitError{Code: -1, Signal: "killed"}
	case p.broken:
		return &harness.ExitError{Code: 1}
	case p.tr.Code != 0:
		return &harness.ExitError{Code: p.tr.Code}
	}
	return nil
}

// Kill stops the replay at once.
func (p *Pipe) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.killed {
		p.killed = true
		p.out.Reset()
		p.stopLocked()
	}
	return nil
}

// finish runs when the test ends: it reports the client lines never
// written, unless the test failed already or the pipe was killed, and
// stops the replay.
func (p *Pipe) finish() {
	p.mu.Lock()
	if !p.t.Failed() && !p.broken && !p.killed && p.next < len(p.tr.Lines) {
		p.reportLocked("ended")
	}
	p.mu.Unlock()
	p.Kill()
	<-p.done
}
