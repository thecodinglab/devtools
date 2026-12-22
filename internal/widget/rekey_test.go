package widget

import "testing"

func TestRekeyKeepsTheAnchorTheSelectionAndTheDrag(t *testing.T) {
	s := &Scroll{top: anchor{key: "was", line: 3}}
	s.Rekey("was", "now")
	s.Rekey("other", "else")
	if key, line := s.Top(); key != "now" || line != 3 {
		t.Errorf("the anchor is on %q line %d", key, line)
	}
	p := &Painter{}
	p.sel.a, p.sel.b, p.drag.anchor = selEnd{key: "was", item: "was"}, selEnd{key: "part", item: "was"}, selEnd{key: "was", item: "was"}
	p.RekeySelection("was", "now")
	if a, b, d := p.sel.a, p.sel.b, p.drag.anchor; a.key != "now" || a.item != "now" || b.key != "part" || b.item != "now" || d.key != "now" || d.item != "now" {
		t.Errorf("the ends are %+v and %+v, the drag's %+v", a, b, d)
	}
}
