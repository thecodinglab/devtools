package client

// The answers of the outer terminal that a slow link cuts in two. The
// reader of bubbletea (ultraviolet) waits 50 ms for the rest of an escape
// sequence; past that it hands on what it has as a uv.UnknownEvent, and
// the rest, when it comes, as keys: CSI ? 997 ; and then "2" and "n"
// typed into the focused pane, or OSC 11 ; rgb:e1e1/e2e2 and then its
// end. The window takes such a start of an answer (replyHead) as the
// answer it is, gathers the keys that continue it (replyTail) and hands
// on the answer whole, as if it had come in one read.
//
// What is cut after ESC or ESC [ (or ESC ]) alone is not found: the
// reader has made Escape or alt+[ of it, which a user types as well, and
// no window can tell the two apart without holding those keys back.

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

// replyWait is how long after its start the rest of a cut answer may
// come; a key after that is a key.
const replyWait = 2 * time.Second

// replyMax bounds a gathered answer; past it what was gathered is dropped
// and the keys go on as keys.
const replyMax = 512

// replyTail is the start of an answer, waiting for its rest.
type replyTail struct {
	seq   []byte
	csi   bool // a CSI, which ends with its final byte; else a string
	until time.Time
}

// replyHead reports whether an unknown event is the start of an answer
// that was cut: a CSI with a private marker (?, >, =) and parameters but
// no final byte, or an OSC, DCS or APC string without its end.
func replyHead(s string) (csi, ok bool) {
	switch {
	case len(s) >= 3 && s[0] == 0x1b && s[1] == '[' && (s[2] == '?' || s[2] == '>' || s[2] == '='):
		for i := 3; i < len(s); i++ {
			if s[i] < 0x20 || s[i] > 0x3f {
				return false, false
			}
		}
		return true, true
	case len(s) >= 3 && s[0] == 0x1b && (s[1] == ']' || s[1] == 'P' || s[1] == '_'):
		return false, !strings.ContainsAny(s[2:], "\x07\x1b")
	}
	return false, false
}

// keyBytes are the bytes of the answer a key the reader made of them
// stands for: a printable character, ctrl+g for BEL and alt+\ for ST.
func keyBytes(k tea.KeyPressMsg) []byte {
	switch {
	case len(k.Text) == 1 && k.Text[0] >= 0x20 && k.Text[0] < 0x7f:
		return []byte(k.Text)
	case k.Text == "" && k.Code == 'g' && k.Mod == tea.ModCtrl:
		return []byte{0x07}
	case k.Text == "" && k.Code == '\\' && k.Mod == tea.ModAlt:
		return []byte("\x1b\\")
	}
	return nil
}

// gather takes the key k into the answer that waits: done is the whole
// answer once k ended it, took whether k was part of it. A key that
// cannot continue the answer, or comes after replyWait, is not taken.
func (r *replyTail) gather(k tea.KeyPressMsg, now time.Time) (done []byte, took bool) {
	if now.After(r.until) {
		return nil, false
	}
	b := keyBytes(k)
	if len(b) == 0 || len(r.seq)+len(b) > replyMax {
		return nil, false
	}
	if r.csi {
		// parameters and intermediates go on, a final byte ends it
		if len(b) != 1 {
			return nil, false
		}
		r.seq = append(r.seq, b[0])
		if b[0] >= 0x40 {
			return r.seq, true
		}
		return nil, true
	}
	r.seq = append(r.seq, b...)
	if b[0] == 0x07 || b[0] == 0x1b {
		return r.seq, true
	}
	return nil, true
}

// TerminalAnswer is the message bubbletea hands the model for an answer
// of the terminal, b, in one read: ultraviolet's event, with the colour
// answers as bubbletea's messages. The model uses it for an answer it
// gathered (replyTail); clienttest answers DA1 with it as a terminal
// does.
func TerminalAnswer(b []byte) tea.Msg {
	var d uv.EventDecoder
	_, ev := d.Decode(b)
	switch e := ev.(type) {
	case uv.ForegroundColorEvent:
		return tea.ForegroundColorMsg(e)
	case uv.BackgroundColorEvent:
		return tea.BackgroundColorMsg(e)
	case uv.CursorColorEvent:
		return tea.CursorColorMsg(e)
	}
	return ev
}

// cutReply follows the answers cut in two (replyTail): it returns the
// message to go on with, or nil when msg went into an answer that waits.
// Only a key ends the wait: one that does not continue the answer is a
// key, and what was gathered is dropped, as the unknown event would have
// been. Every other message (an update of the fleet, a timer) passes.
func (m *Model) cutReply(msg tea.Msg) tea.Msg {
	now := m.hk.Now()
	if k, ok := msg.(tea.KeyPressMsg); ok && m.cut != nil {
		done, took := m.cut.gather(k, now)
		if took {
			if done == nil {
				return nil
			}
			m.cut = nil
			return TerminalAnswer(done)
		}
		m.cut = nil
	}
	if u, ok := msg.(uv.UnknownEvent); ok {
		if csi, ok := replyHead(string(u)); ok {
			m.cut = &replyTail{seq: []byte(u), csi: csi, until: now.Add(replyWait)}
			return nil
		}
	}
	return msg
}
