package index

import (
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/harness"
	"devtools/internal/proto"
)

// The results of a listing on the server protocol (proto.AISearchResult,
// capability ai-index): ToWire is the answering machine's side, FromWire
// the caller's. Both bound every text field and strip its control
// characters, the answering side so that its answer fits its bound, the
// caller because the answer is another machine's, untrusted however it
// was made.
//
// Updated travels as RFC 3339 to the nanosecond: the cursor's position is
// a time in nanoseconds, and a time cut to the second would put a
// conversation of another machine on the wrong side of it, so that a page
// would skip or repeat it.

// ToWire is the result of one page of this machine's listing, named
// machine, for a caller on another machine. Every text is cut to its
// bound of proto (titles to proto.MaxAITitle bytes, snippets to
// proto.MaxAISnippet, directories to proto.MaxAIPath) on a rune boundary,
// with its control characters stripped. When the encoding would pass
// proto.MaxAISearchResult, the conversations at the end of the page are
// left out until it fits, and Next goes on after the last one kept.
func ToWire(res Results, machine string) proto.AISearchResult {
	out := proto.AISearchResult{
		Machine:       wireText(machine, proto.MaxAIMachine),
		Conversations: make([]proto.AIConversation, 0, len(res.Items)),
		Next:          res.Next,
	}
	for _, r := range res.Items {
		c := proto.AIConversation{
			Ref:       r.Ref.String(),
			Harnesses: []string{},
			Title:     wireText(r.Title, proto.MaxAITitle),
			Snippet:   wireText(r.Snippet, proto.MaxAISnippet),
			Cwd:       wireText(r.Cwd, proto.MaxAIPath),
			Worktree:  wireText(r.Worktree, proto.MaxAIPath),
			Updated:   r.Updated.UTC().Format(time.RFC3339Nano),
			Live:      r.Live,
			Status:    wireText(r.Status, proto.MaxAIStatus),
		}
		for _, h := range r.Harnesses {
			if len(c.Harnesses) < proto.MaxAIHarnesses {
				c.Harnesses = append(c.Harnesses, string(h))
			}
		}
		if !r.Parent.IsZero() {
			c.Parent = r.Parent.String()
		}
		out.Conversations = append(out.Conversations, c)
	}
	out.Notices = wireNotices(res.Notices)

	// The encoding grows with every conversation by its own encoding and
	// a comma; one conversation is far below the bound, so at least one
	// is always kept. The count that fits with the Next it came with is
	// only the first guess: the Next of a cut page is the position of its
	// last conversation, which may be longer than the one it replaces or
	// be where there was none, so every count is measured again with its
	// own Next in place, a conversation less each time until it fits.
	size := wireSize(out)
	if size <= proto.MaxAISearchResult {
		return out
	}
	all := out.Conversations
	n := len(all)
	for n > 1 && size > proto.MaxAISearchResult {
		n--
		size -= wireSize(all[n]) + 1
	}
	for {
		out.Conversations = all[:n]
		last := res.Items[n-1]
		out.Next = encodeCursor(position{Updated: last.Updated.UnixNano(), Ref: last.Ref.String()})
		if n == 1 || wireSize(out) <= proto.MaxAISearchResult {
			return out
		}
		n--
	}
}

// wireNotices are the notices of a page on the wire: at most
// proto.MaxAINotices, every field cut and stripped.
func wireNotices(ns []Notice) []proto.AINotice {
	var out []proto.AINotice
	for _, n := range ns {
		if len(out) == proto.MaxAINotices {
			break
		}
		out = append(out, proto.AINotice{
			Source: wireText(string(n.Source), proto.MaxAIStatus),
			Kind:   wireText(string(n.Kind), proto.MaxAIStatus),
			Detail: wireText(n.Detail, proto.MaxAIDetail),
		})
	}
	return out
}

// wireSize is the length of v as json.Marshal encodes it, HTML escapes
// included, as the answer is printed and relayed.
func wireSize(v any) int {
	b, _ := json.Marshal(v) // structs of strings, bools and slices of them
	return len(b)
}

// FromWire is the page of another machine's answer as a page of this
// index, every result labelled with label, the caller's name of that
// machine, whatever the answer calls itself, and marked Remote. A
// conversation whose ref ParseRef does not read, or whose time does not
// parse as RFC 3339 or falls outside the nanoseconds of an int64 since
// the Unix epoch (the years 1678 to 2262, which a cursor's position
// holds), is dropped; a parent that is not a ref is left out; a harness that is not
// one is dropped. Every text is cut and stripped as ToWire does, and at
// most MaxLimit conversations and proto.MaxAINotices notices are taken:
// another machine's answer is untrusted, whatever build made it.
func FromWire(res proto.AISearchResult, label string) Results {
	out := Results{Items: []Result{}}
	for _, c := range res.Conversations {
		if len(out.Items) == MaxLimit {
			break
		}
		if len(c.Ref) > proto.MaxAIRef {
			continue
		}
		ref, err := ParseRef(c.Ref)
		if err != nil {
			continue
		}
		updated, err := time.Parse(time.RFC3339Nano, c.Updated)
		if err != nil || !cursorTime(updated) {
			continue
		}
		r := Result{
			Ref:      ref,
			Title:    wireText(c.Title, proto.MaxAITitle),
			Snippet:  wireText(c.Snippet, proto.MaxAISnippet),
			Cwd:      wireText(c.Cwd, proto.MaxAIPath),
			Worktree: wireText(c.Worktree, proto.MaxAIPath),
			Updated:  updated,
			Live:     c.Live,
			Status:   wireText(c.Status, proto.MaxAIStatus),
			Machine:  label,
			Remote:   true,
		}
		for _, h := range c.Harnesses {
			if n := harness.Name(h); n.Valid() && len(r.Harnesses) < proto.MaxAIHarnesses {
				r.Harnesses = append(r.Harnesses, n)
			}
		}
		if c.Parent != "" && len(c.Parent) <= proto.MaxAIRef {
			if p, err := ParseRef(c.Parent); err == nil {
				r.Parent = p
			}
		}
		out.Items = append(out.Items, r)
	}
	// Of another machine's cursor a merge reads only whether there is a
	// next page, as the merged page's own position goes to every machine;
	// internal/ai/peers sends it back unchanged to its machine alone, to
	// continue a page the bound of the wire cut short.
	out.Next = cutUTF8(res.Next, maxCursor)
	for _, n := range res.Notices {
		if len(out.Notices) == proto.MaxAINotices {
			break
		}
		out.Notices = append(out.Notices, Notice{
			Source: Source(wireText(n.Source, proto.MaxAIStatus)),
			Kind:   NoticeKind(wireText(n.Kind, proto.MaxAIStatus)),
			Detail: wireText(n.Detail, proto.MaxAIDetail),
		})
	}
	return out
}

// The first and the last instant a cursor's position holds: its time is
// nanoseconds since the Unix epoch in an int64.
var (
	firstCursorTime = time.Unix(0, math.MinInt64)
	lastCursorTime  = time.Unix(0, math.MaxInt64)
)

// cursorTime reports whether t is within the times of a cursor's
// position, where UnixNano gives its instant rather than wrapping. A
// time outside them would sort where it belongs but give a position
// before or after others it is not, so that a page skips or repeats
// them.
func cursorTime(t time.Time) bool {
	return !t.Before(firstCursorTime) && !t.After(lastCursorTime)
}

// wireText is s as one field of the wire: invalid UTF-8 replaced, every
// control character stripped (line breaks and tabs become a space, any
// other, an escape's ESC among them, is removed), and the rest cut to at
// most max bytes on a rune boundary.
func wireText(s string, max int) string {
	s = strings.ToValidUTF8(s, string(utf8.RuneError))
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\v' || r == '\f':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
	return cutUTF8(s, max)
}
