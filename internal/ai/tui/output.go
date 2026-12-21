package tui

import (
	"strings"

	"devtools/internal/ai/harness"
	"devtools/internal/screen"
	"devtools/internal/syntax"
	"devtools/internal/widget"
)

// Command output: the output of a command (or of a tool that streams
// some) with its colours, in a capped panel of the card's body that scrolls
// by itself and follows the output while the command runs.
//
// The output arrives as the item's Output, SGR and all, and grows with
// every delta. An outputView turns it into spans through the screen's SGR
// reader, which keeps its style at the end of what it read, so each frame
// converts only the bytes appended since the last one, and an escape cut
// between two deltas is completed by the next. The spans go into a
// widget.Stream, which wraps only the paragraphs an append touched. Other
// escapes and control characters are dropped (screen.SGRReader).

// outputPanelRows is the most rows an output's panel takes, and
// outputPanelShare the share of the screen's height it takes at most (a
// third).
const (
	outputPanelRows  = 12
	outputPanelShare = 3
)

// commandLang is the grammar a command line is highlighted with.
var commandLang = "bash"

// outputView is the converted output of one item.
type outputView struct {
	src    string // the output read so far: a prefix of the item's Output
	r      screen.SGRReader
	stream *widget.Stream
	ended  bool // the reader was flushed: the output is final
	shown  bool // some text that is not blank was read
	// nl is a newline that ended what was read, held back until text
	// follows it: output ends with a newline, which would leave a blank
	// row at the bottom of the panel.
	nl bool
	// resets counts the times the output was read again from its start:
	// a new stream starts its versions anew, and the panel's version
	// tells the two apart.
	resets uint64
	// onRead, when set, sees each piece handed to the reader (the tests).
	onRead func(string)
}

// update brings the view up to out, the item's whole output as it stands;
// final says that it will not grow, and flushes what the reader holds. An
// output that does not start with what was read (a snapshot that replaced
// it) is read again from the start.
func (o *outputView) update(out string, final bool) {
	if o.stream == nil || !strings.HasPrefix(out, o.src) || o.ended && len(out) > len(o.src) {
		o.src, o.r, o.stream, o.ended, o.shown, o.nl = "", screen.SGRReader{}, widget.NewStream(), false, false, false
		o.resets++
	}
	if add := out[len(o.src):]; add != "" {
		if o.onRead != nil {
			o.onRead(add)
		}
		o.append(o.r.Read(add))
		o.src = out
	}
	if final && !o.ended {
		o.append(o.r.Flush())
		o.ended = true
	}
}

// append adds runs to the stream, a newline held before them and the
// newline that ends them held.
func (o *outputView) append(runs []screen.Run) {
	if len(runs) == 0 {
		return
	}
	spans := make([]widget.Span, 0, len(runs)+1)
	if o.nl {
		spans = append(spans, widget.Span{Text: "\n"})
	}
	for _, r := range runs {
		spans = append(spans, widget.Span{Text: r.Text, Style: r.Style})
		o.shown = o.shown || strings.TrimSpace(r.Text) != ""
	}
	last := &spans[len(spans)-1]
	last.Text, o.nl = strings.CutSuffix(last.Text, "\n")
	o.stream.Append(spans...)
}

// outputElement is the output of e's item in its panel, nil when it has
// none: at most outputRows high, or as high as the output of a card shown
// whole. The panel's version is that of the stream with its resets, the
// panel's cap and the styles' generation, so a tick of the card's spinner
// lays nothing of it out again.
func (t *transcript) outputElement(e *entry) *widget.Element {
	out := e.item.Output
	if strings.TrimSpace(out) == "" && e.out == nil {
		return nil
	}
	if e.out == nil {
		e.out = &outputView{}
	}
	e.out.update(out, e.item.State != harness.ItemRunning)
	if !e.out.shown {
		return nil
	}
	if e.outPanel == nil {
		e.outPanel = &widget.Panel{}
	}
	rows := t.outputRows
	if e.whole {
		rows = 0 // no cap
	}
	return &widget.Element{
		Key:     e.item.ID + keyOutput,
		Version: (e.out.resets<<48 | e.out.stream.Version()<<8 | uint64(rows&0xff)) ^ t.st.gen,
		Stream:  e.out.stream,
		Panel:   e.outPanel,
		MaxH:    rows,
	}
}

// commandElement is the command line of e's item highlighted as Bash, at
// most bodyLines lines of it, or all of them on a card shown whole.
func (t *transcript) commandElement(e *entry) []*widget.Element {
	cmd := e.item.Command
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	n := bodyLines
	if e.whole {
		n = -1
	}
	shown, more := codeLines(cmd, n)
	el := widget.Text(codeSpans(shown, syntax.Highlight(commandLang, []byte(shown)), t.st.ink, t.st)...)
	if more > 0 {
		return []*widget.Element{el, cardMore(e.item.ID, keyMoreCmd, more, t.st)}
	}
	return []*widget.Element{el}
}
