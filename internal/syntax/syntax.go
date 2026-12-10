// Package syntax highlights source code with tree-sitter (section 8 of
// docs/ai-plan.md, "Syntax highlighting"). It is used for the code blocks of
// markdown, for diff views and for the contents of Write and Edit tool cards.
//
// Highlight turns a whole source into styled byte ranges; a Doc keeps the
// tree of a block that is still streaming, so that each appended piece is
// parsed incrementally and only the changed range is highlighted again.
// Every result is a list of Spans: sorted, non-overlapping byte ranges of the
// source, each with a ui.Role and attributes. Bytes no span covers are drawn
// in the default style.
//
// The grammars and the parser are C, compiled through cgo by their Go
// bindings. A build without cgo (the cross vet of CHECK) has no grammar:
// Highlight returns no spans there and every block is drawn plain
// (nocgo.go). A failed or timed-out parse, a source over MaxSource and a
// language without a grammar are drawn plain too, never reported as an
// error.
//
// The package imports no devtools package except ui (rule 6), and it is the
// only package that imports the tree-sitter modules (rule 16).
package syntax

import (
	"strings"
	"time"

	"devtools/internal/ui"
)

// MaxSource is the largest source that is parsed, in bytes. A larger source
// gets no spans. A full parse of 1 MiB took 133 ms for Go and 65 ms for
// Python in P0, so ParseBudget usually ends a parse well before this bound.
const MaxSource = 1 << 20

// ParseBudget is the time one parse may take, the parse of a markdown block
// and of all its inline content together. The parser cancels the parse
// when it is spent, and a parse that ends after it is dropped; the source
// then gets no spans. 50 ms covers about 380 KB of Go
// or 800 KB of Python (P0).
const ParseBudget = 50 * time.Millisecond

// Style is how a highlighted range is drawn: a role of the theme plus
// attributes. The zero Style is the default style (RoleInk, no attribute);
// no Span carries it. Every role a Style can have is one of the 16 palette
// colours, or the default colour, in the palette tier of the theme.
type Style struct {
	Role      ui.Role
	Bold      bool
	Italic    bool
	Underline bool
}

// Span is one highlighted byte range [Start, End) of a source. Start < End.
type Span struct {
	Start, End int
	Style
}

// aliases maps every fence name and file extension the package knows to
// the canonical name of its grammar. The keys are lower case. A canonical
// name maps to itself. Nix, SQL and C++ are not here (queries/VERSIONS says
// why), so a block of theirs is drawn plain.
var aliases = map[string]string{
	"go": "go", "golang": "go",
	"rust": "rust", "rs": "rust",
	"python": "python", "py": "python", "python3": "python", "pyi": "python",
	"javascript": "javascript", "js": "javascript", "jsx": "javascript", "mjs": "javascript", "cjs": "javascript", "node": "javascript",
	"typescript": "typescript", "ts": "typescript", "mts": "typescript", "cts": "typescript",
	"tsx":  "tsx",
	"json": "json", "jsonc": "json",
	"yaml": "yaml", "yml": "yaml",
	"toml": "toml",
	"bash": "bash", "sh": "bash", "zsh": "bash", "shell": "bash", "shellscript": "bash",
	"c": "c", "h": "c",
	"lua":  "lua",
	"html": "html", "htm": "html", "xhtml": "html",
	"css":      "css",
	"markdown": "markdown", "md": "markdown",
	"diff": "diff", "patch": "diff",
}

// Lang returns the canonical name of the grammar for name, a fence's info
// string or a file extension, and whether there is one. Only the first word
// of the info string counts, case is ignored, and a leading "." (an
// extension) or "{." (a pandoc attribute) is dropped: "Go", "go title=x",
// ".go" and "{.go}" all give "go". An empty or unknown name gives "", false.
func Lang(name string) (string, bool) {
	f := strings.Fields(name)
	if len(f) == 0 {
		return "", false
	}
	n := strings.ToLower(f[0])
	n = strings.TrimPrefix(n, "{")
	n = strings.TrimSuffix(n, "}")
	n = strings.TrimPrefix(n, ".")
	c, ok := aliases[n]
	return c, ok
}

// LangOfPath returns the grammar for a file path by its extension, as a
// diff view picks it, and whether there is one. The whole extension after
// the last "." of the file name is looked up, case ignored: unlike a
// fence's info string, a file name has no words after its language, so
// "notes.go backup" has the extension "go backup" and no grammar.
func LangOfPath(path string) (string, bool) {
	i := strings.LastIndexAny(path, "./")
	if i < 0 || path[i] != '.' {
		return "", false
	}
	c, ok := aliases[strings.ToLower(path[i+1:])]
	return c, ok
}
