package guard

// The in-band probe of 3.4 c: XTVERSION (CSI > q), then DA1 (CSI c); and,
// only for a terminal that named itself kitty or Ghostty, kitty's
// graphics query, then DA1 again.

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"devtools/internal/graphics"
)

// queries is everything the first stage of Probe writes: XTVERSION first,
// then DA1. A terminal answers in order, so the DA1 answer marks the end of
// what it has to say.
const queries = "\x1b[>q\x1b[c"

// newQueryID is the image id of a probe's graphics query, a fresh one for
// every probe, drawn from [2^24, 2^32-1]: above every id a window gives its
// images (24 bits, client/images.go), though the query's image is never
// kept anyway. A terminal that knows the protocol answers
// ESC _ G i=<id> ; OK ST, and only an OK under this probe's id counts, so
// an OK that was waiting before the query went out (another probe's
// answer that came late, or one typed or pasted) is no answer, whichever
// read it arrives in. The tests replace it.
var newQueryID = func() uint32 {
	return 1<<24 + rand.Uint32N(math.MaxUint32-1<<24+1)
}

// kittyQueries is everything the second stage writes: kitty's query (a=q)
// of an image of one pixel under id, which the terminal checks and does
// not keep, then DA1. The query's answer counts only when it comes before
// DA1's.
func kittyQueries(id uint32) string {
	return string(graphics.Query(id)) + "\x1b[c"
}

// maxName bounds the XTVERSION name kept from an answer. A longer answer is
// cut, which keeps its prefix and so its verdict.
const maxName = 512

// maxAPC bounds the bytes of an APC string the parser keeps. The kitty
// answer it looks for ("Gi=4294967295;OK" at the longest) is far shorter;
// a longer string is read to its end and is no answer.
const maxAPC = 64

// deadliner is a terminal whose reads can time out, as an *os.File of a
// terminal or pipe opened by the program is.
type deadliner interface {
	SetReadDeadline(t time.Time) error
}

// writeDeadliner is a terminal whose writes can time out, as such an
// *os.File's can too.
type writeDeadliner interface {
	SetWriteDeadline(t time.Time) error
}

// Probe asks the terminal on rw for XTVERSION and DA1 and waits up to
// timeout for the answers. When XTVERSION named a terminal that draws
// kitty's Unicode placeholders (graphics.DrawsPlaceholders: kitty 0.28 or
// later, Ghostty 1.0 or later) and DA1 was answered, it asks a second time,
// with kitty's graphics query and DA1, and waits for that answer within
// the same timeout: Probe never takes longer than timeout in all.
// Answer.Graphics is true when the query's OK, under the fresh id of this
// probe (newQueryID), came before the second DA1 answer. A terminal that
// did not name itself so (devtools, tmux, libghostty, xterm or none at
// all) is never sent the query, so no APC reaches a terminal that might
// show it as text.
//
// The first stage writes its two queries in one write and reads until the
// DA1 answer arrives or the timeout ends; a terminal that is silent is not
// an error, it is an Answer without anything in it, which Answer.Nested
// passes. Every byte that is not one of the answers (keys typed meanwhile,
// other answers) is read and discarded, also what follows a DA1 answer in
// the same read. The error is for a terminal that could not be asked: a
// failed write, a read that failed other than by the timeout, or a timeout
// that is not positive. The second stage cannot fail Probe and cannot
// change the verdict: its name answers are not kept, and a write or read
// that fails there, like silence, means no graphics. Its write is bounded
// by the same deadline as the reads (SetWriteDeadline), so a terminal that
// stopped reading cannot hold Probe past its timeout either; a terminal
// whose writes cannot be bounded so is not asked about graphics at all. A
// write cut short by the deadline may leave the terminal inside an
// unfinished APC string; that takes a terminal that answered the first
// stage and then read nothing for the rest of the timeout.
//
// When rw has SetReadDeadline and it works, the reads use it and the
// deadline is cleared before Probe returns. Otherwise one goroutine reads
// for both stages, and after the timeout it stays blocked in its read
// until the next bytes arrive, which it then drops; a caller that reads rw
// afterwards passes a terminal it opened itself (os.OpenFile of /dev/tty),
// whose deadline works.
func Probe(rw io.ReadWriter, timeout time.Duration) (Answer, error) {
	if rw == nil {
		return Answer{}, errors.New("guard: no terminal to probe")
	}
	if timeout <= 0 {
		return Answer{}, fmt.Errorf("guard: probe timeout %v is not positive", timeout)
	}
	if err := writeAll(rw, queries); err != nil {
		return Answer{}, fmt.Errorf("guard: probe the terminal: %w", err)
	}
	deadline := time.Now().Add(timeout)
	var next func() ([]byte, bool, error)
	if d, ok := rw.(deadliner); ok && d.SetReadDeadline(deadline) == nil {
		defer d.SetReadDeadline(time.Time{})
		next = deadlineReads(rw)
	} else {
		var stop func()
		next, stop = timerReads(rw, deadline)
		defer stop()
	}
	var p answerParser
	da1, err := untilDA1(next, &p)
	if err != nil {
		return p.answer(), fmt.Errorf("guard: read the terminal's answer: %w", err)
	}
	if !da1 || !graphics.DrawsPlaceholders(p.xtversion) {
		return p.answer(), nil
	}
	// The second stage is optional, so its write must not outlast the
	// deadline: a terminal that answered the first stage and then stopped
	// reading would otherwise hold the attach in a write that no read
	// deadline or timer ends. Without a write deadline that works, or
	// without time left, the terminal is not asked.
	wd, ok := rw.(writeDeadliner)
	if !ok || !time.Now().Before(deadline) || wd.SetWriteDeadline(deadline) != nil {
		return p.answer(), nil
	}
	defer wd.SetWriteDeadline(time.Time{})
	id := newQueryID()
	if writeAll(rw, kittyQueries(id)) != nil {
		return p.answer(), nil
	}
	p.second, p.queryID = true, id
	if da1, err := untilDA1(next, &p); da1 && err == nil {
		p.graphics = p.kittyOK
	}
	return p.answer(), nil
}

// writeAll writes s in one write; a write that took less is an error.
func writeAll(w io.Writer, s string) error {
	n, err := io.WriteString(w, s)
	if err == nil && n != len(s) {
		err = io.ErrShortWrite
	}
	return err
}

// untilDA1 feeds p what next returns until a DA1 answer (true), the
// deadline (false) or a read error. next returns the bytes of one read,
// whether the deadline has passed, and the read's error otherwise.
func untilDA1(next func() ([]byte, bool, error), p *answerParser) (bool, error) {
	for {
		b, expired, err := next()
		if p.feed(b) {
			return true, nil
		}
		if expired {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// deadlineReads reads r, whose read deadline is set, one read a call.
func deadlineReads(r io.Reader) func() ([]byte, bool, error) {
	buf := make([]byte, 256)
	return func() ([]byte, bool, error) {
		n, err := r.Read(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return buf[:n], true, nil
		}
		return buf[:n], false, err
	}
}

// timerReads reads r in one goroutine, which both stages share, and ends
// every call at the deadline. stop lets the goroutine end: at once when it
// waits to hand over a read, else after its next read.
func timerReads(r io.Reader, deadline time.Time) (next func() ([]byte, bool, error), stop func()) {
	type chunk struct {
		b   []byte
		err error
	}
	chunks := make(chan chunk)
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := r.Read(buf)
			c := chunk{b: append([]byte(nil), buf[:n]...), err: err}
			select {
			case chunks <- c:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(time.Until(deadline))
	expired, ended := false, false
	next = func() ([]byte, bool, error) {
		if expired {
			return nil, true, nil
		}
		if ended {
			// the goroutine returned after a read error, which the stage
			// that got it ended with: nothing more comes
			return nil, false, io.ErrUnexpectedEOF
		}
		select {
		case c := <-chunks:
			ended = c.err != nil
			return c.b, false, c.err
		case <-timer.C:
			expired = true
			return nil, true, nil
		}
	}
	stop = func() {
		timer.Stop()
		close(done)
	}
	return next, stop
}

// state is where the parser is in the byte stream.
type state int

const (
	ground      state = iota
	escape            // after ESC
	dcsStart          // after ESC P
	dcsGT             // after ESC P >
	dcsName           // inside ESC P > | ..., collecting the name
	dcsNameEsc        // ESC inside the name: ST, or the start of something else
	dcsOther          // inside another DCS string, until ST
	dcsOtherEsc       // ESC inside another DCS string
	csiStart          // after ESC [
	csiDA1            // after ESC [ ? and parameters
	csiOther          // inside another CSI sequence, until its final byte
	apc               // inside an APC string (ESC _ ...), until ST
	apcEsc            // ESC inside an APC string
)

// answerParser finds the XTVERSION answer (DCS > | name ST), the DA1 answer
// (CSI ? params c) and, in the second stage, kitty's answer to the query
// (APC G i=<id> ; OK ST) in a stream that may hold anything else, split
// across reads at any byte. It keeps O(maxName + maxAPC) memory whatever
// it is fed.
type answerParser struct {
	st        state
	name      []byte // the name being collected
	xtversion string // the XTVERSION answer kept so far
	haveXT    bool
	da1       bool
	params    int    // parameter bytes after ESC [ ?
	apc       []byte // the APC string being collected, at most maxAPC bytes
	apcLong   bool   // it was longer

	// second is set once the graphics query went out under queryID: from
	// then on no name is kept, and kittyOK records an OK under that id.
	// graphics is set when the second stage's DA1 answer found kittyOK
	// set.
	second   bool
	queryID  uint32
	kittyOK  bool
	graphics bool
}

func (p *answerParser) answer() Answer {
	return Answer{XTVersion: p.xtversion, DA1: p.da1, Graphics: p.graphics}
}

// feed parses b and reports whether the DA1 answer arrived; the bytes after
// it are not looked at.
func (p *answerParser) feed(b []byte) bool {
	for _, c := range b {
		if p.step(c) {
			p.da1 = true
			return true
		}
	}
	return false
}

// step takes one byte and reports whether it ended a DA1 answer.
func (p *answerParser) step(c byte) bool {
	const esc = 0x1b
	switch p.st {
	case ground:
		if c == esc {
			p.st = escape
		}
	case escape:
		switch c {
		case 'P':
			p.st = dcsStart
		case '[':
			p.st = csiStart
		case '_':
			p.st = apc
			p.apc, p.apcLong = p.apc[:0], false
		case esc:
			p.st = escape
		default:
			p.st = ground
		}
	case dcsStart:
		switch c {
		case '>':
			p.st = dcsGT
		case esc:
			p.st = escape
		default:
			p.st = dcsOther
		}
	case dcsGT:
		switch c {
		case '|':
			p.st = dcsName
			p.name = p.name[:0]
		case esc:
			p.st = escape
		default:
			p.st = dcsOther
		}
	case dcsName:
		if c == esc {
			p.st = dcsNameEsc
		} else if len(p.name) < maxName {
			p.name = append(p.name, c)
		}
	case dcsNameEsc:
		if c == '\\' {
			p.st = ground
			if !p.second {
				p.keepName(string(p.name))
			}
			return false
		}
		// The string ended without ST: it is no answer, and the ESC starts
		// whatever comes next.
		p.st = escape
		return p.step(c)
	case dcsOther:
		if c == esc {
			p.st = dcsOtherEsc
		}
	case dcsOtherEsc:
		if c == '\\' {
			p.st = ground
			return false
		}
		p.st = escape
		return p.step(c)
	case csiStart:
		switch {
		case c == '?':
			p.st = csiDA1
			p.params = 0
		case c == esc:
			p.st = escape
		case c >= 0x40 && c <= 0x7e:
			p.st = ground
		default:
			p.st = csiOther
		}
	case csiDA1:
		switch {
		case c >= '0' && c <= '9' || c == ';':
			p.params++
		case c == 'c' && p.params > 0:
			p.st = ground
			return true
		case c == esc:
			p.st = escape
		case c >= 0x40 && c <= 0x7e:
			p.st = ground
		default:
			p.st = csiOther
		}
	case csiOther:
		switch {
		case c == esc:
			p.st = escape
		case c >= 0x40 && c <= 0x7e:
			p.st = ground
		}
	case apc:
		switch {
		case c == esc:
			p.st = apcEsc
		case len(p.apc) < maxAPC:
			p.apc = append(p.apc, c)
		default:
			p.apcLong = true
		}
	case apcEsc:
		if c == '\\' {
			p.st = ground
			if p.second && !p.apcLong && isKittyOK(p.apc, p.queryID) {
				p.kittyOK = true
			}
			return false
		}
		// The string ended without ST: it is no answer.
		p.st = escape
		return p.step(c)
	}
	return false
}

// isKittyOK reports whether the content of an APC string is kitty's OK to
// the query under id: G, keys among which i=<id>, then ";OK". Any other
// answer (an error such as ENODATA, another id) is not.
func isKittyOK(b []byte, id uint32) bool {
	s := string(b)
	if len(s) == 0 || s[0] != 'G' {
		return false
	}
	keys, payload, ok := strings.Cut(s[1:], ";")
	if !ok || payload != "OK" {
		return false
	}
	return slices.Contains(strings.Split(keys, ","), "i="+strconv.FormatUint(uint64(id), 10))
}

// keepName records a complete XTVERSION answer. The first one is kept,
// unless a later one is on the refused list and the kept one is not: two
// answers can only mean that one of them was typed or pasted, and the guard
// fails closed.
func (p *answerParser) keepName(name string) {
	if !p.haveXT {
		p.xtversion, p.haveXT = name, true
		return
	}
	if _, kept := refusedName(p.xtversion); kept {
		return
	}
	if _, now := refusedName(name); now {
		p.xtversion = name
	}
}
