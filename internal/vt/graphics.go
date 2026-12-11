//go:build cgo

package vt

/*
#include <stdint.h>
#include <stddef.h>
#include <ghostty/vt.h>

// dt_stop_t is what Write reads of a GhosttyTerminalWriteStop: the bytes
// consumed, the boundaries reached, how a string ended and the byte that
// started or ended it.
typedef struct {
	size_t consumed;
	uint32_t reached;
	int end;
	uint8_t byte;
} dt_stop_t;

// dt_write_until feeds the terminal up to and including the first byte
// that reaches one of the boundaries (terminal.h,
// ghostty_terminal_vt_write_until). The result is the library's:
// GHOSTTY_SUCCESS at a boundary, GHOSTTY_NO_VALUE when every byte was
// consumed without one, an error when nothing was consumed.
static GhosttyResult dt_write_until(GhosttyTerminal t, const uint8_t *p, size_t n, uint32_t b, dt_stop_t *o) {
	GhosttyTerminalWriteStop s = GHOSTTY_INIT_SIZED(GhosttyTerminalWriteStop);
	GhosttyResult r = ghostty_terminal_vt_write_until(t, p, n, b, &s);
	o->consumed = s.consumed;
	o->reached = s.reached;
	o->end = (int)s.end;
	o->byte = s.byte;
	return r;
}

// dt_kitty_off sets the kitty image storage limit to 0: the engine drops
// every image and placement it has and takes no kitty graphics command
// (terminal.h, GHOSTTY_TERMINAL_OPT_KITTY_IMAGE_STORAGE_LIMIT). It also
// sets the bytes the engine's APC handler buffers of a kitty command to 0:
// the storage limit is consulted only once a command ended, so without
// this the handler would still hold up to 65 MiB of one unfinished command
// (terminal.h, GHOSTTY_TERMINAL_OPT_APC_MAX_BYTES_KITTY).
static GhosttyResult dt_kitty_off(GhosttyTerminal t) {
	uint64_t zero = 0;
	size_t none = 0;
	GhosttyResult r = ghostty_terminal_set(t, GHOSTTY_TERMINAL_OPT_KITTY_IMAGE_STORAGE_LIMIT, &zero);
	if (r != GHOSTTY_SUCCESS) return r;
	return ghostty_terminal_set(t, GHOSTTY_TERMINAL_OPT_APC_MAX_BYTES_KITTY, &none);
}

// dt_kitty_limit is the kitty image storage limit of the active screen;
// UINT64_MAX when the library cannot say.
static uint64_t dt_kitty_limit(GhosttyTerminal t) {
	uint64_t v = 0;
	if (ghostty_terminal_get(t, GHOSTTY_TERMINAL_DATA_KITTY_IMAGE_STORAGE_LIMIT, &v) != GHOSTTY_SUCCESS) return UINT64_MAX;
	return v;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"strconv"
	"unsafe"
)

// The capture of kitty graphics commands (Options.OnGraphics). libghostty-vt
// 1.0.1 has a kitty graphics store of its own, on by default with 10 MB per
// screen, which decodes PNG only through a callback devtools does not
// install. A pane that hands the commands to Go turns it off, so the
// engine keeps no images and answers no query: the hook answers.
//
// The commands are found with the parse that updates the terminal
// (ghostty_terminal_vt_write_until): outside a string Write stops at the
// byte that starts an APC, SOS or PM string, inside one at the byte that
// ends it (or starts another). The bytes consumed inside an APC are its
// content. A string ended by 0x9C is complete there. A string ended by ESC
// is complete only once the next byte is the backslash of ST: the engine
// leaves the string at the ESC, but ESC and CAN (or ESC and any other
// byte) is no terminator, and the command is dropped. Nothing is forwarded
// or rewritten: every byte still goes through the engine once, in order.
//
// A live upgrade carries no state of the capture: Restore rebuilds it from
// the engine's continuation, which holds the unfinished string whole
// (resumeGraphics), and Encode refuses a terminal whose command waits for
// the byte after its ESC, which the continuation no longer holds.
//
// Known limit: the placeholder cells a program draws with a kitty image
// (U+10EEEE with diacritics, the image id in the foreground) are ordinary
// text and reach clients, but a placement id carried in the underline
// colour (SGR 58) without an underline is dropped by the row encoder
// (rows.go, normal) because the grammar of 4.2.5 cannot say it.

// defaultGraphicsMax is GraphicsMax when Options leaves it at 0: the
// continuation limit, because a pane in the middle of a longer command
// could not be frozen for a live upgrade anyway (snapshot.go).
const defaultGraphicsMax = continuationMax

// graphicsKeep is the largest buffer kept between commands; a larger one,
// grown by one long command, is let go once that command was handled.
const graphicsKeep = 64 << 10

// The boundaries and ends of terminal.h, as Go constants.
const (
	boundaryAPCStart = C.GHOSTTY_TERMINAL_BOUNDARY_APC_START
	boundaryAPCEnd   = C.GHOSTTY_TERMINAL_BOUNDARY_APC_END
	endSTEsc         = C.GHOSTTY_TERMINAL_STRING_END_ST_ESC
	endSTC1          = C.GHOSTTY_TERMINAL_STRING_END_ST_C1
)

// graphicsState is the capture of one terminal. Invariants: buf is empty
// unless keep and either in or pending; len(buf) and cap(buf) never exceed
// max; over is set only while in; in and pending are never both set; with
// hold set, counted(cap(buf)) is what hold granted and free did not take
// back.
type graphicsState struct {
	max     int              // GraphicsMax, positive
	hold    func(n int) bool // GraphicsHold, nil when the buffer is not counted
	free    func(n int)      // GraphicsFree
	in      bool             // inside an APC, SOS or PM string whose start Write saw
	keep    bool             // the string is an APC that may still be a kitty command
	over    bool             // its content passed max: it is dropped whole
	pending bool             // a kitty command ended by ESC waits for the next byte
	buf     []byte           // the content so far
}

// initGraphics turns the engine's own kitty store off when the hook is set
// (New and Restore; the snapshot decoder restores with a limit of 0
// already, but a terminal of New starts with 10 MB).
func (t *term) initGraphics() error {
	t.graphics = graphicsState{max: t.o.GraphicsMax, hold: t.o.GraphicsHold, free: t.o.GraphicsFree}
	if t.graphics.max <= 0 {
		t.graphics.max = defaultGraphicsMax
	}
	if t.o.OnGraphics == nil {
		return nil
	}
	if r := C.dt_kitty_off(t.h); r != C.GHOSTTY_SUCCESS {
		return errors.New("vt: kitty storage limit: result " + strconv.Itoa(int(r)))
	}
	return nil
}

// resumeGraphics rebuilds the capture of a restored terminal from the
// engine's continuation (Restore, with the hook set): the bytes of the
// unfinished sequence the snapshot was taken in, at most continuationMax.
// They go through a scratch terminal of 1x1 with the same capture, so the
// string is recognised by the engine's own parse, and the restored
// terminal's state is not touched. A continuation that already completed
// a command (an ESC that ended one, from a build that encoded it) reports
// nothing. When the library cannot give the continuation or a scratch
// terminal (it does not, short of memory) the capture starts outside any
// string, as it did before: losing the rest of one command is better than
// losing the pane.
func (t *term) resumeGraphics() {
	g := &t.graphics
	cont, err := t.continuation()
	if err != nil || len(cont) == 0 {
		return
	}
	var h C.GhosttyTerminal
	if r := C.ghostty_terminal_new(nil, &h, 1, 1); r != C.GHOSTTY_SUCCESS || h == nil {
		return
	}
	defer C.ghostty_terminal_free(h)
	if r := C.dt_kitty_off(h); r != C.GHOSTTY_SUCCESS {
		return
	}
	g.feed(h, cont, func() {})
	if g.pending {
		g.reset()
	}
}

// continuation is a copy of the engine's continuation: empty at ground,
// at most continuationMax bytes (the tracking limit of dt_defaults and of
// the snapshot decoder).
func (t *term) continuation() ([]byte, error) {
	var n C.size_t
	r := C.ghostty_terminal_continuation_buf(t.h, nil, 0, &n)
	if r == C.GHOSTTY_SUCCESS && n == 0 {
		return nil, nil
	}
	if r != C.GHOSTTY_OUT_OF_SPACE || n == 0 || n > continuationMax {
		return nil, fmt.Errorf("vt: the continuation: result %d, %d bytes", int(r), int(n))
	}
	buf := make([]byte, int(n))
	if r := C.ghostty_terminal_continuation_buf(t.h, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(buf))), n, &n); r != C.GHOSTTY_SUCCESS || int(n) != len(buf) {
		return nil, fmt.Errorf("vt: the continuation: result %d, %d bytes", int(r), int(n))
	}
	return buf, nil
}

// kittyLimit is the engine's kitty image storage limit of the active
// screen (TestWithTheHookTheEngineAnswersNoKittyQueryAndKeepsNoImages).
func (t *term) kittyLimit() uint64 { return uint64(C.dt_kitty_limit(t.h)) }

// writeGraphics feeds one piece of Write to the engine and hands each
// complete kitty command to OnGraphics as the engine reaches its end, its
// reply queued there. When no string starts in the piece this is one call
// of the library, as plain Write is.
func (t *term) writeGraphics(p []byte) { t.graphics.feed(t.h, p, t.deliver) }

// feed feeds p to the engine h, stopping at every boundary of an APC, SOS
// or PM string, and calls done for each complete kitty command, with buf
// holding it, before the engine reads the byte after its terminator.
func (g *graphicsState) feed(h C.GhosttyTerminal, p []byte, done func()) {
	for len(p) > 0 {
		if g.pending {
			// The byte after the ESC that ended a kitty command: only a
			// backslash makes it ST. The engine has not read it yet, so
			// a reply comes before that of anything after the command.
			if p[0] == '\\' {
				done()
			}
			g.reset()
		}
		// Outside a string only a start matters: an end without one (the
		// rest of a string a snapshot restored mid-way) is not even
		// reported. Inside, a start is asked for too, because an 8-bit
		// introducer ends the string and starts another in one byte.
		want := C.uint32_t(boundaryAPCStart)
		if g.in {
			want |= boundaryAPCEnd
		}
		var s C.dt_stop_t
		r := C.dt_write_until(h, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(p))), C.size_t(len(p)), want, &s)
		n := int(s.consumed)
		if (r != C.GHOSTTY_SUCCESS && r != C.GHOSTTY_NO_VALUE) || n <= 0 || n > len(p) {
			// The library refused the call and consumed nothing (it
			// never does with these arguments): the rest goes in whole,
			// and the string, if any, is not reported.
			C.ghostty_terminal_vt_write(h, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(p))), C.size_t(len(p)))
			g.reset()
			return
		}
		if r == C.GHOSTTY_NO_VALUE {
			if g.in {
				g.collect(p[:n])
			}
			return
		}
		if s.reached&boundaryAPCEnd != 0 && g.in {
			g.collect(p[:n-1]) // the byte that ended the string is not content
			switch {
			case s.end == endSTC1:
				if g.complete() {
					done()
				}
				g.reset()
			case s.end == endSTEsc && g.complete():
				g.in, g.pending = false, true
			default:
				g.reset()
			}
		}
		if s.reached&boundaryAPCStart != 0 {
			g.reset()
			g.in = true
			// '_' after ESC or 0x9F start an APC; 'X', '^', 0x98 and 0x9E
			// start SOS and PM strings, whose content is never kept.
			g.keep = s.byte == '_' || s.byte == 0x9f
		}
		p = p[n:]
	}
}

// complete reports whether the string being ended is a kitty command that
// fit within max.
func (g *graphicsState) complete() bool {
	return g.keep && !g.over && len(g.buf) > 0 && g.buf[0] == 'G'
}

// collect adds content of the current string to the buffer: nothing once
// the string is known not to be a kitty command or to be too long.
func (g *graphicsState) collect(b []byte) {
	if !g.keep || g.over || len(b) == 0 {
		return
	}
	if len(g.buf) == 0 && b[0] != 'G' {
		g.keep = false // another protocol's APC: nothing of it is kept
		return
	}
	need := len(g.buf) + len(b)
	if need > g.max {
		g.drop()
		return
	}
	if need > cap(g.buf) {
		// Grown by hand so that the capacity, not only the length, stays
		// within max and is what hold granted: twice the buffer, or just
		// what the content needs when hold has no room for more.
		grow := min(max(2*cap(g.buf), need, 256), g.max)
		if !g.take(counted(grow) - counted(cap(g.buf))) {
			grow = need
			if !g.take(counted(grow) - counted(cap(g.buf))) {
				g.drop()
				return
			}
		}
		nb := make([]byte, len(g.buf), grow)
		copy(nb, g.buf)
		g.buf = nb
	}
	g.buf = append(g.buf, b...)
}

// counted is the part of a buffer of capacity c that GraphicsHold
// counts: what is past graphicsKeep. A buffer of up to graphicsKeep is
// kept between commands and holds every chunk of a transmit in kitty's
// chunks of 4096 bytes, so it is bounded per terminal and never asked
// for; only one long command grows past it, and that part is asked for.
func counted(c int) int { return max(c-graphicsKeep, 0) }

// take asks hold for n more counted bytes of buffer; true without hold
// or when n is 0.
func (g *graphicsState) take(n int) bool { return n <= 0 || g.hold == nil || g.hold(n) }

// drop marks the current string too long, or without room, and lets its
// buffer go: nothing more of it is collected.
func (g *graphicsState) drop() {
	g.over = true
	g.release()
}

// release lets the buffer go and gives its capacity back to free (reset
// of a long command, drop, and the terminal's free).
func (g *graphicsState) release() {
	if c := counted(cap(g.buf)); c > 0 && g.free != nil {
		g.free(c)
	}
	g.buf = nil
}

// deliver hands the complete command to OnGraphics and queues its reply.
func (t *term) deliver() {
	g := &t.graphics
	if !g.complete() || t.o.OnGraphics == nil {
		return
	}
	if reply := t.o.OnGraphics(g.buf); len(reply) > 0 {
		t.replies = append(t.replies, reply...) // copied
	}
}

// reset leaves the current string, or drops the command waiting for the
// byte after its ESC: the next one starts empty. A buffer grown past
// graphicsKeep by one long command is let go.
func (g *graphicsState) reset() {
	g.in, g.keep, g.over, g.pending = false, false, false, false
	if cap(g.buf) > graphicsKeep {
		g.release()
	}
	g.buf = g.buf[:0]
}
