// Package guard is the nesting guard: the environment check and the probe
// of the outer terminal, and the Pass that every Multiplexer.Enter and
// client.Run need (3.4, 5.3.7 of the plan). The probe also learns whether
// the terminal draws kitty's Unicode placeholders (P6b), which the window
// claims in its hello. It imports the standard library and
// internal/graphics only, which imports no devtools package (import rule
// 18), and nothing that could forge a Pass (unsafe, reflect).
//
// This file was a contract (6.2, P1-00b), read-only for P1-11, which
// wrote Env, Probe, Answer.Nested and Check in place of stub.go; P6b
// extends Answer and Pass.
package guard

import "errors"

// Nested says what the terminal is inside. Where is "devtools" or "tmux";
// Host comes from the XTVERSION answer when it carries one.
type Nested struct{ Where, Host string }

// Answer is what the outer terminal answered to the probe.
type Answer struct {
	XTVersion string // name and version as answered; "" when no XTVERSION answer arrived
	DA1       bool   // a DA1 answer arrived
	// Graphics: XTVERSION named a terminal that draws kitty's Unicode
	// placeholders (graphics.DrawsPlaceholders), and it answered the
	// graphics query of Probe's second stage with OK before its DA1 answer.
	Graphics bool
}

// Pass proves that Check ran and found neither a devtools pane nor tmux
// around this terminal. Only Check returns a valid one: the field is
// unexported and there is no constructor, so &Pass{} and nil are both
// invalid.
type Pass struct {
	ok     bool
	answer Answer // what the terminal answered to Check's probe
}

// Valid is false for nil and for the zero value.
func (p *Pass) Valid() bool { return p != nil && p.ok }

// Answer is what the terminal answered to the probe of the Check that made
// the pass, so that nothing after Check needs to probe again. It is empty
// for nil and for the zero value, which no probe made.
func (p *Pass) Answer() Answer {
	if p == nil {
		return Answer{}
	}
	return p.answer
}

// ErrNoPass is returned by whoever needs a valid Pass and got none.
var ErrNoPass = errors.New("devtools: no guard pass")
