package index

import (
	"errors"
	"fmt"
	"strings"

	"devtools/internal/ai/store"
)

// Source names where a conversation is kept: devtools, the conversations
// of devtools ai, the only source a Ref addresses. Claude and Codex name
// the harnesses' own stores, which a text search reads for the sessions
// a devtools conversation ran (List) and which a Notice may be of; a
// session or a thread of theirs is never a conversation of its own.
type Source string

const (
	SourceDevtools Source = "devtools"
	SourceClaude   Source = "claude"
	SourceCodex    Source = "codex"
)

// Ref addresses one conversation of devtools ai. Its text form is
// "devtools:<id>"; ParseRef also takes the bare id, the form `devtools ai
// resume` prints.
type Ref struct {
	Source Source
	ID     string
}

// String returns "<source>:<id>", which ParseRef reads back.
func (r Ref) String() string { return string(r.Source) + ":" + r.ID }

// IsZero reports whether r addresses nothing.
func (r Ref) IsZero() bool { return r == Ref{} }

// ParseRef reads a reference: "devtools:<id>" or a bare id. The id is
// checked as Valid checks it.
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

// Valid checks a reference: a conversation of devtools ai, whose id is one
// store.NewID makes, so that it never names a path outside the state
// directory. A session of Claude Code or a thread of Codex is no
// conversation of devtools ai: errForeign.
func (r Ref) Valid() error {
	switch r.Source {
	case SourceDevtools:
		if !store.Valid(r.ID) {
			return fmt.Errorf("index: %q is not a devtools conversation id", r.ID)
		}
		return nil
	case SourceClaude, SourceCodex:
		return fmt.Errorf("index: %w: %s", errForeign, r)
	}
	return fmt.Errorf("index: %w %q: use devtools", errSource, r.Source)
}

var (
	errSource  = errors.New("no source")
	errForeign = errors.New("the sessions of Claude Code and Codex are not conversations of devtools ai")
)
