package tui

import "devtools/internal/widget"

// The shared pieces of the look of devtools ai.
//
// Content is drawn in ink; everything that frames it (rails, rules,
// borders, placeholders) in the comment role, so that it stays behind the
// text it frames. The accent marks where the reader is or what runs now,
// the warning what wants them. No view shows key hints: the list of every
// key (keys.go) names them all.

// selectRow sets row on the raised ground when on and the theme has one:
// the highlighted row of a menu or a list, beside its highlight bar.
func (st *styles) selectRow(row *widget.Element, on bool) *widget.Element {
	if on {
		row.Style = st.codeGround
	}
	return row
}
