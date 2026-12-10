package syntax

import (
	"testing"

	"devtools/internal/ui"
)

func TestACaptureNameTakesItsLongestPrefix(t *testing.T) {
	for name, want := range map[string]highlight{
		"keyword":              {ok: true, style: Style{Role: ui.RoleAccent}},
		"keyword.function":     {ok: true, style: Style{Role: ui.RoleAccent}},
		"string.escape":        {ok: true, style: Style{Role: ui.RoleWarning}},
		"string.special.path":  {ok: true, style: Style{Role: ui.RoleStrong}},
		"string.special.key":   {ok: true},
		"function.method.call": {ok: true, style: Style{Role: ui.RoleStrong, Bold: true}},
		"type.builtin":         {ok: true, style: Style{Role: ui.RoleAccent, Italic: true}},
		"constant.builtin":     {ok: true, style: Style{Role: ui.RoleWarning}},
		"variable.builtin":     {ok: true, weak: true},
		"punctuation.special":  {ok: true, weak: true},
		"none":                 {ok: true},
		"spell":                {},
		"injection.content":    {},
		"_private":             {},
		"keywordish":           {},
	} {
		if got := captureHighlight(name); got != want {
			t.Errorf("capture %q: %+v, want %+v", name, got, want)
		}
	}
}

func TestABarePatternIsOneNodeWithoutContext(t *testing.T) {
	for pattern, want := range map[string]bool{
		"(identifier) @variable":                                  true,
		"[\n  \"if\"\n  \"else\"\n] @keyword":                     true,
		"[ (true) (false) ] @constant.builtin":                    true,
		"\"(\" @punctuation.bracket":                              true,
		"\")\" @punctuation.bracket ; (a (b))":                    true,
		"\"#\" @punctuation":                                      true,
		"(call_expression function: (identifier) @function)":      false,
		"((identifier) @constant (#match? @constant \"^[A-Z]\"))": false,
		"(pair key: (_) @string.special.key)":                     false,
		"(string \"\\\"(\" @x)":                                   false,
	} {
		if got := bare(pattern); got != want {
			t.Errorf("bare(%q) = %v, want %v", pattern, got, want)
		}
	}
}

func TestATieIsWonByContextThenStrengthThenTheLaterPattern(t *testing.T) {
	for _, c := range []struct {
		a, b rank
		want bool
	}{
		{rank{bare: false, weak: true, pattern: 0}, rank{bare: true, weak: false, pattern: 9}, true},
		{rank{bare: true, weak: false, pattern: 0}, rank{bare: true, weak: true, pattern: 9}, true},
		{rank{pattern: 9}, rank{pattern: 0}, true},
		{rank{pattern: 0}, rank{pattern: 9}, false},
		{rank{pattern: 3}, rank{pattern: 3}, false},
	} {
		if got := c.a.beats(c.b); got != c.want {
			t.Errorf("%+v beats %+v = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
