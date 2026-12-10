//go:build !cgo

package syntax

// This file exists so that the cross vet of CHECK (CGO_ENABLED=0 go vet)
// type-checks the package. Without cgo there is no grammar: every source is
// drawn plain. No build of the product uses it: every binary is built with
// cgo.

// Highlight returns no spans: the build has no grammar.
func Highlight(lang string, src []byte) []Span { return nil }

// Doc counts the bytes of a block; without cgo it never has spans, so it
// keeps no text.
type Doc struct {
	n int
}

// NewDoc returns an empty Doc that stays plain.
func NewDoc(lang string) *Doc { return &Doc{} }

// Append counts the bytes of p.
func (d *Doc) Append(p []byte) {
	if d != nil {
		d.n += len(p)
	}
}

// Spans returns nil: the build has no grammar.
func (d *Doc) Spans() []Span { return nil }

// Len is the length of the text in bytes.
func (d *Doc) Len() int {
	if d == nil {
		return 0
	}
	return d.n
}

// Close does nothing: the Doc holds no C memory.
func (d *Doc) Close() {}
