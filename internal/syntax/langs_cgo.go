//go:build cgo

package syntax

import (
	"embed"
	"fmt"
	"sync"
	"unsafe"

	ts "github.com/tree-sitter/go-tree-sitter"

	tsbash "github.com/tree-sitter/tree-sitter-bash/bindings/go"
	tsc "github.com/tree-sitter/tree-sitter-c/bindings/go"
	tscss "github.com/tree-sitter/tree-sitter-css/bindings/go"
	tsdiff "github.com/tree-sitter/tree-sitter-diff/bindings/go"
	tsgo "github.com/tree-sitter/tree-sitter-go/bindings/go"
	tshtml "github.com/tree-sitter/tree-sitter-html/bindings/go"
	tsjs "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	tsjson "github.com/tree-sitter/tree-sitter-json/bindings/go"
	tspython "github.com/tree-sitter/tree-sitter-python/bindings/go"
	tsrust "github.com/tree-sitter/tree-sitter-rust/bindings/go"
	tsts "github.com/tree-sitter/tree-sitter-typescript/bindings/go"

	tslua "github.com/tree-sitter-grammars/tree-sitter-lua/bindings/go"
	tsmd "github.com/tree-sitter-grammars/tree-sitter-markdown/bindings/go"
	tstoml "github.com/tree-sitter-grammars/tree-sitter-toml/bindings/go"
	tsyaml "github.com/tree-sitter-grammars/tree-sitter-yaml/bindings/go"
)

// The queries are copies of the upstream highlights.scm files, one
// directory per grammar (queries/VERSIONS names their versions and
// sources). go:embed cannot reach a file of another module.
//
//go:embed queries/*/highlights.scm
var queryFiles embed.FS

// grammar is one tree-sitter language and its highlight query.
type grammar struct {
	name     string                // the directory of its query under queries/
	language func() unsafe.Pointer // the binding's TSLanguage

	once  sync.Once
	lang  *ts.Language
	query *ts.Query
	caps  []highlight // per capture index of query
	bare  []bool      // per pattern index of query: the pattern is bare
	err   error
}

// syntaxLang is a canonical language: its grammar, and for markdown the
// grammar of the inline content (markdown is split into a block and an
// inline grammar; the inline one parses the ranges of the block tree's
// inline nodes).
type syntaxLang struct {
	block  *grammar
	inline *grammar // nil but for markdown
}

// inlineKind is the node of the block grammar whose range the inline
// grammar parses, as markdown's injections.scm says.
const inlineKind = "inline"

func newGrammar(name string, language func() unsafe.Pointer) *grammar {
	return &grammar{name: name, language: language}
}

// langs holds one entry per canonical name of aliases. Each grammar
// compiles its query once, on first use, and keeps the query, the
// language and the capture table for the life of the process: at most one
// query per grammar (17), never closed, so no Highlight compiles one again.
// Every parser, tree and query cursor, which are per use, is closed.
var langs = map[string]*syntaxLang{
	"go":         {block: newGrammar("go", tsgo.Language)},
	"rust":       {block: newGrammar("rust", tsrust.Language)},
	"python":     {block: newGrammar("python", tspython.Language)},
	"javascript": {block: newGrammar("javascript", tsjs.Language)},
	"typescript": {block: newGrammar("typescript", tsts.LanguageTypescript)},
	"tsx":        {block: newGrammar("tsx", tsts.LanguageTSX)},
	"json":       {block: newGrammar("json", tsjson.Language)},
	"yaml":       {block: newGrammar("yaml", tsyaml.Language)},
	"toml":       {block: newGrammar("toml", tstoml.Language)},
	"bash":       {block: newGrammar("bash", tsbash.Language)},
	"c":          {block: newGrammar("c", tsc.Language)},
	"lua":        {block: newGrammar("lua", tslua.Language)},
	"html":       {block: newGrammar("html", tshtml.Language)},
	"css":        {block: newGrammar("css", tscss.Language)},
	"markdown": {
		block:  newGrammar("markdown", tsmd.Language),
		inline: newGrammar("markdown_inline", tsmd.InlineLanguage),
	},
	"diff": {block: newGrammar("diff", tsdiff.Language)},
}

// load compiles the grammar's query once. A query that does not compile
// leaves the grammar without highlighting (every source of it drawn plain)
// and the error in g.err, which TestEveryQueryCompilesAgainstItsGrammar
// reports.
func (g *grammar) load() error {
	g.once.Do(func() {
		src, err := queryFiles.ReadFile("queries/" + g.name + "/highlights.scm")
		if err != nil {
			g.err = err
			return
		}
		lang := ts.NewLanguage(g.language())
		q, qerr := ts.NewQuery(lang, string(src))
		if qerr != nil {
			g.err = fmt.Errorf("queries/%s/highlights.scm: %v", g.name, qerr)
			return
		}
		names := q.CaptureNames()
		caps := make([]highlight, len(names))
		for i, n := range names {
			caps[i] = captureHighlight(n)
		}
		bareOf := make([]bool, q.PatternCount())
		for i := range bareOf {
			bareOf[i] = bare(string(src[q.StartByteForPattern(uint(i)):q.EndByteForPattern(uint(i))]))
		}
		g.lang, g.query, g.caps, g.bare = lang, q, caps, bareOf
	})
	return g.err
}

// lookup returns the language of a canonical name with its grammars
// loaded, or nil when there is none or its query does not compile.
func lookup(name string) *syntaxLang {
	l := langs[name]
	if l == nil || l.block.load() != nil {
		return nil
	}
	if l.inline != nil && l.inline.load() != nil {
		return nil
	}
	return l
}
