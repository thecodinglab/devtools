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
// typed, never shown.
var wordVars = map[string]bool{"bindings": true, "localeVars": true, "utf8Codesets": true, "argKeys": true, "envDebug": true, "cmdHarness": true, "cmdResume": true}

// TestEveryWordOfTheTuiComesFromUi reads the package's source: a string
// literal with a letter in it may stand only where it is no word on
// screen: an import path, an argument of a function of internal/ui (the
// kind of ui.AI and its arguments), a constant whose name starts with key
// (the keys of elements), or one of wordVars.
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
// focus between the panes of devtools, and ctrl+s is P4.
func TestTheViewBindsNoPaneKey(t *testing.T) {
	for _, k := range []string{"ctrl+h", "ctrl+j", "ctrl+k", "ctrl+l", "ctrl+s"} {
		if _, ok := bindings[k]; ok {
			t.Errorf("%s is bound", k)
		}
	}
}
