package syntax

import (
	"strings"

	"devtools/internal/ui"
)

// How a capture name of a highlight query becomes a Style (section 8,
// "Capture names map to theme roles").
//
// A name is matched by its longest prefix in captureStyles, a prefix ending
// at a dot: "function.method.call" takes the entry of "function.method" if
// there is one, else that of "function". A name no entry matches is not a
// highlight at all (for example "spell" or "injection.content", which other
// editors use): it is ignored, and it hides nothing beneath it.
//
// variable, operator, property and punctuation are entries of the default
// style on purpose. Upstream queries capture most identifiers as variable
// and every operator as operator (3,668 of 9,844 Go spans in P0), so
// colouring them would colour almost everything. They still take part in
// the innermost rule: an identifier inside a string interpolation is drawn
// in the default style, not as the string around it.
//
// The query files mix two naming schemes, the tree-sitter one ("text.title",
// "string.special.key") and the newer one ("markup.heading"); both are
// mapped. Every role used here is drawn with a colour of the 16 (or the
// default colour) in the palette tier of the theme, so highlighting reads on
// light and dark backgrounds alike.

// captureStyles is the style of each capture-name prefix. A key is a full
// dotted prefix.
var captureStyles = map[string]Style{
	// Keywords and the like.
	"keyword":      {Role: ui.RoleAccent},
	"conditional":  {Role: ui.RoleAccent},
	"repeat":       {Role: ui.RoleAccent},
	"exception":    {Role: ui.RoleAccent},
	"include":      {Role: ui.RoleAccent},
	"preproc":      {Role: ui.RoleAccent},
	"storageclass": {Role: ui.RoleAccent},
	"tag":          {Role: ui.RoleAccent},

	// Strings and their escapes.
	"string":             {Role: ui.RoleStrong},
	"character":          {Role: ui.RoleStrong},
	"string.special.key": {},
	"string.escape":      {Role: ui.RoleWarning},
	"escape":             {Role: ui.RoleWarning},

	"comment": {Role: ui.RoleComment},

	// Functions.
	"function":    {Role: ui.RoleStrong, Bold: true},
	"method":      {Role: ui.RoleStrong, Bold: true},
	"constructor": {Role: ui.RoleAccent, Italic: true},

	// Types.
	"type":      {Role: ui.RoleAccent, Italic: true},
	"attribute": {Italic: true},

	// Constants and literals.
	"constant": {Role: ui.RoleWarning},
	"number":   {Role: ui.RoleWarning},
	"float":    {Role: ui.RoleWarning},
	"boolean":  {Role: ui.RoleWarning},

	// The default style, named so that they hide what is beneath them.
	"variable":    {},
	"parameter":   {},
	"field":       {},
	"property":    {},
	"operator":    {},
	"punctuation": {},
	"label":       {},
	"module":      {},
	"namespace":   {},
	"embedded":    {},
	"none":        {},

	// Markdown, in both naming schemes.
	"text.title":     {Role: ui.RoleStrong, Bold: true},
	"markup.heading": {Role: ui.RoleStrong, Bold: true},
	"text.literal":   {Role: ui.RoleStrong},
	"markup.raw":     {Role: ui.RoleStrong},
	"text.uri":       {Role: ui.RoleAccent, Underline: true},
	"markup.link":    {Role: ui.RoleAccent},
	"text.reference": {Role: ui.RoleAccent},
	"text.emphasis":  {Italic: true},
	"markup.italic":  {Italic: true},
	"text.strong":    {Bold: true},
	"markup.strong":  {Bold: true},
	"markup.quote":   {Role: ui.RoleComment},
	"markup.list":    {Role: ui.RoleAccent},

	// Diffs.
	"diff.plus":  {Role: ui.RoleAccent},
	"diff.minus": {Role: ui.RoleError},
	"diff.delta": {Role: ui.RoleWarning},
}

// weakCaptures are the prefixes that capture almost every node of their
// kind, such as (identifier) @variable. A capture of one of them loses a tie
// to any other (see beats).
var weakCaptures = map[string]bool{
	"variable": true, "parameter": true, "field": true, "property": true,
	"operator": true, "punctuation": true, "label": true, "module": true,
	"namespace": true,
}

// highlight is what a capture name of a query means: whether it is a
// highlight at all, its style, and whether it is weak.
type highlight struct {
	ok    bool  // the name is a highlight
	style Style // its style
	weak  bool  // its prefix is one of weakCaptures
}

// captureHighlight returns the meaning of a capture name. A name starting
// with "_" is private to a query's predicates and is never a highlight.
func captureHighlight(name string) highlight {
	if strings.HasPrefix(name, "_") {
		return highlight{}
	}
	for p := name; ; {
		if s, ok := captureStyles[p]; ok {
			return highlight{ok: true, style: s, weak: weakCaptures[p]}
		}
		i := strings.LastIndexByte(p, '.')
		if i < 0 {
			return highlight{}
		}
		p = p[:i]
	}
}

// rank is the standing of one capture in a tie: two captures of one byte
// range (one node, or a node and its only child), of which one is drawn.
type rank struct {
	bare    bool // its pattern is bare (see bare)
	weak    bool // its name is weak (see weakCaptures)
	pattern uint // the index of its pattern in the query
}

// beats reports whether a capture of rank a wins a tie with one of rank b.
// A capture of a bare pattern loses to one of a pattern with context or a
// predicate; then a weak capture loses to one that is not; then the later
// pattern of the query wins.
//
// The last rule is tree-sitter-highlight's since 0.22, which the newer
// queries are written for: Python and YAML put the catch-all patterns, such
// as (identifier) @variable or (string_scalar) @string, before the specific
// ones. The older queries (Go, JSON, and TypeScript, which lists its own
// patterns before those it inherits) put the specific patterns
// first, for the rule before it, under which the first pattern won. The
// first two rules make both kinds come out as their authors meant: a method
// call in Go is a function and not a property, a key in YAML a property and
// not a string.
func (a rank) beats(b rank) bool {
	if a.bare != b.bare {
		return !a.bare
	}
	if a.weak != b.weak {
		return !a.weak
	}
	return a.pattern > b.pattern
}

// bare reports whether the source text of a query pattern is bare: one
// node, or an alternation of nodes, without a parent, a child, a field or a
// predicate, such as (identifier) @variable or ["if" (true)] @keyword. Every
// parenthesized group of a bare pattern holds a node name and nothing else.
// Strings and comments of the pattern are skipped.
func bare(pattern string) bool {
	isName := func(c byte) bool {
		return c == '_' || c == '.' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '"':
			for i++; i < len(pattern) && pattern[i] != '"'; i++ {
				if pattern[i] == '\\' {
					i++
				}
			}
		case ';':
			for i < len(pattern) && pattern[i] != '\n' {
				i++
			}
		case '#', ')':
			return false
		case '(':
			// (name) with optional spaces, and nothing else.
			j := i + 1
			for j < len(pattern) && isSpace(pattern[j]) {
				j++
			}
			start := j
			for j < len(pattern) && isName(pattern[j]) {
				j++
			}
			if j == start {
				return false
			}
			for j < len(pattern) && isSpace(pattern[j]) {
				j++
			}
			if j == len(pattern) || pattern[j] != ')' {
				return false
			}
			i = j
		}
	}
	return true
}
