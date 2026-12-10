//go:build !cgo

package syntax

import "testing"

func TestWithoutCgoEveryBlockIsDrawnPlain(t *testing.T) {
	src := []byte("package p\n\n// a comment\nfunc f() string { return \"s\" }\n")
	if spans := Highlight("go", src); spans != nil {
		t.Fatalf("Highlight without cgo = %v, want no spans", spans)
	}
	d := NewDoc("go")
	d.Append(src)
	if d.Spans() != nil || d.Len() != len(src) {
		t.Fatalf("a Doc without cgo has spans %v and %d bytes", d.Spans(), d.Len())
	}
	d.Close()
	if name, ok := Lang("golang"); !ok || name != "go" {
		t.Fatalf("Lang(golang) = %q, %v without cgo", name, ok)
	}
}
