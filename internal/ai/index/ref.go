package index

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"devtools/internal/ai/store"
)

// Source names where a conversation is kept (section 7 of the plan, the
// typed reference): a devtools conversation of its own record, a session
// Claude Code stored, or a thread of Codex's.
type Source string

const (
	SourceDevtools Source = "devtools"
	SourceClaude   Source = "claude"
	SourceCodex    Source = "codex"
)

// maxRefID bounds the id of a Claude session or a Codex thread: both are
// UUIDs in practice, and a longer id is not one either harness made.
const maxRefID = 256

// Ref addresses one conversation of one source. Its text form is
// "<source>:<id>"; ParseRef also takes a bare devtools id, the form
// `devtools ai resume` prints.
type Ref struct {
	Source Source
	ID     string
}

// String returns "<source>:<id>", which ParseRef reads back.
func (r Ref) String() string { return string(r.Source) + ":" + r.ID }

// IsZero reports whether r addresses nothing.
func (r Ref) IsZero() bool { return r == Ref{} }

// ParseRef reads a reference: "devtools:<id>", "claude:<id>",
// "codex:<id>", or a bare devtools id. The id is checked as Valid checks
// it.
func ParseRef(s string) (Ref, error) {
	if store.Valid(s) {
		return Ref{Source: SourceDevtools, ID: s}, nil
	}
	src, id, ok := strings.Cut(s, ":")
	if !ok {
		return Ref{}, fmt.Errorf("index: %q is not a conversation reference", s)
	}
	r := Ref{Source: Source(src), ID: id}
	if err := r.Valid(); err != nil {
		return Ref{}, err
	}
	return r, nil
}

// Valid checks a reference: a devtools id must be one store.NewID makes,
// so that it never names a path outside the state directory; a Claude
// session id names a file under <home>/.claude/projects, so it holds no
// separator, no leading dot and nothing but letters, digits, '-' and '_';
// a Codex thread id goes to Codex as a string, so it only has to be short
// and printable. Both are at most maxRefID bytes.
func (r Ref) Valid() error {
	switch r.Source {
	case SourceDevtools:
		if !store.Valid(r.ID) {
			return fmt.Errorf("index: %q is not a devtools conversation id", r.ID)
		}
		return nil
	case SourceClaude:
		if r.ID == "" || len(r.ID) > maxRefID {
			return fmt.Errorf("index: %q is not a claude session id", r.ID)
		}
		for _, c := range r.ID {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return fmt.Errorf("index: %q is not a claude session id", r.ID)
			}
		}
		return nil
	case SourceCodex:
		if r.ID == "" || len(r.ID) > maxRefID || strings.IndexFunc(r.ID, func(c rune) bool {
			return unicode.IsSpace(c) || !unicode.IsPrint(c)
		}) >= 0 {
			return fmt.Errorf("index: %q is not a codex thread id", r.ID)
		}
		return nil
	}
	return errUnknownSource(r.Source)
}

func errUnknownSource(s Source) error {
	return fmt.Errorf("index: %w %q: use devtools, claude or codex", errSource, s)
}

var errSource = errors.New("no source")
