package tui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// wordVars are the package variables whose strings are names, never shown:
// the key names of bubbletea, the locale variables and the spellings of
// UTF-8 in their values, the members of a tool's JSON input, the debug
// variable, and the slash commands the view takes for itself, which are
// typed, never shown, the words of a diff's headers, the grammar of a
// command line, the keys of vim as typed (the motions, the keys the
// arrows stand for, the motion cw changes over) and the extensions of the image files a paste attaches and the type of plain
// text, the reasons an image is drawn as its chip (the chip is shown, they
// are not), the item type of codex's imageView and the magic bytes of the
// image types, the item types of a workflow's phase in its overview and of
// the fold line of a turn on its rail, the tool of codex that spawns an
// agent and the member of a claude Agent call's input that holds its
// prompt, the devtools tool that spawns a conversation, its server and the
// forms of its input and of an id, the code of the notice the drivers send
// when their harness exited unexpectedly, the tools of claude that the
// fold line of a turn counts as reads or as web searches, and the
// decisions of an approval that a decline answers with, which are the
// harnesses' spellings.
var wordVars = map[string]bool{"bindings": true, "localeVars": true, "utf8Codesets": true, "argKeys": true, "envDebug": true, "cmdHarness": true, "cmdResume": true, "cmdCopyRef": true, "cmdModel": true, "cmdCompact": true, "cmdRewind": true, "cmdFork": true, "cmdTitle": true, "cmdKeys": true, "cmdQuit": true, "vimMotions": true, "vimArrows": true, "lineNames": true, "vimChangeWord": true, "diffSyntax": true, "commandLang": true, "imageExts": true, "textType": true,
	"errImageUnreadable": true, "itemPhase": true, "toolSpawnAgent": true, "promptArg": true, "errImageTooLarge": true, "errImageWebP": true, "toolImageView": true, "imageMagic": true,
	"noticeExited": true, "itemFold": true, "spawnServer": true, "spawnTool": true, "spawnMembers": true, "childID": true, "readTools": true, "webTools": true, "declineDecisions": true}

// TestEveryWordOfTheTuiComesFromUi reads the package's source: a string
// literal with a letter in it may stand only where it is no word on
// screen: an import path, an argument of a function of internal/ui (the
// kind of ui.AI and its arguments), a constant whose name starts with key
// (the keys of elements), one of wordVars, or a value a key typed is
// compared with (a case of a switch, an operand of == or !=), which is
// only ever compared.
func TestEveryWordOfTheTuiComesFromUi(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		allowed := map[*ast.BasicLit]bool{}
		allow := func(n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok {
					allowed[lit] = true
				}
				return true
			})
		}
		for _, imp := range f.Imports {
			allow(imp)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "ui" {
						for _, a := range n.Args {
							allow(a)
						}
					}
				}
			case *ast.ValueSpec:
				for _, id := range n.Names {
					if strings.HasPrefix(id.Name, "key") || wordVars[id.Name] {
						allow(n)
					}
				}
			case *ast.Field:
				if n.Tag != nil {
					allowed[n.Tag] = true
				}
			case *ast.CaseClause:
				for _, e := range n.List {
					if lit, ok := e.(*ast.BasicLit); ok {
						allowed[lit] = true
					}
				}
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					for _, e := range []ast.Expr{n.X, n.Y} {
						if lit, ok := e.(*ast.BasicLit); ok {
							allowed[lit] = true
						}
					}
				}
			}
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || allowed[lit] {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
			}
			if strings.IndexFunc(s, unicode.IsLetter) >= 0 {
				t.Errorf("%s: the literal %s is a word that does not come from internal/ui", fset.Position(lit.Pos()), lit.Value)
			}
			return true
		})
	}
	if checked < 5 {
		t.Fatalf("only %d files were checked", checked)
	}
}

// TestTheViewBindsNoPaneKey: ctrl+h, ctrl+j, ctrl+k and ctrl+l move the
// focus between the panes of devtools and are left unbound; ctrl+s steers
// a message into the running turn, and the keys of the transcript's
// selection and search are bound, none of them a prefix chord or a key of
// the window (client/keys/table.go).
func TestTheViewBindsNoPaneKey(t *testing.T) {
	for _, k := range []string{"ctrl+h", "ctrl+j", "ctrl+k", "ctrl+l"} {
		if _, ok := bindings[k]; ok {
			t.Errorf("%s is bound", k)
		}
	}
	for k, want := range map[string]action{
		"alt+up": actTranscript, "ctrl+r": actSearch, "shift+up": actSelectUp, "shift+down": actSelectDown, "ctrl+s": actSteer,
	} {
		if got, ok := bindings[k]; !ok || got != want {
			t.Errorf("%s is bound to %d, want %d", k, got, want)
		}
	}
}
