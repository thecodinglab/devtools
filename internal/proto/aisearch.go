package proto

import (
	"errors"
	"strings"
)

// Searching the conversations of devtools ai on another machine
// (capability ai-index; section 5 of docs/ai-plan.md, "The index" and
// "Search scopes", and section 2, "Machines"). A caller asks the server of
// a machine for one page of that machine's conversations; the server runs
// its own image as `devtools ai search-answer` with the query in the
// environment (AISearchEnv) and relays the one AISearchResult it prints.
// The server never reads a conversation itself: import rule 1 keeps
// internal/ai out of internal/server.
//
// The answering machine searches every directory (the scope all): the
// worktree and project scopes of the caller mean nothing there. It runs
// no codex, so the Codex threads of its conversations are not searched for
// a text, and a notice of kind skipped says so.
//
// The cursor is the index's opaque position, the same on every machine of
// the same build: the caller sends the Next of its merged page unchanged
// to every machine for the next page, and a page that the bound of the
// answer cut short is continued by sending that machine its own Next. A machine of an older build lacks
// the capability and is not asked.
//
// Every text of a result (titles, snippets, directories, notices) is the
// harness's or the user's, on another machine: untrusted. The answering
// side cuts each field to its bound and strips its control characters
// (index.ToWire), and the receiving side does again (index.FromWire).

// CapAIIndex: ai.search.
const CapAIIndex = "ai-index"

// TypeAISearch is the message type of the search.
const TypeAISearch = "ai.search"

func init() {
	register(func() Typed { return &AISearch{} })
}

// The bounds of ai.search.
const (
	// MaxAISearchText is the longest search text, in bytes, as the index
	// of the answering machine takes it.
	MaxAISearchText = 1 << 10
	// MaxAISearchCursor is the longest cursor: one time and one ref.
	MaxAISearchCursor = 1 << 10
	// MaxAISearchLimit is the most conversations of one page;
	// DefaultAISearchLimit is a Limit of 0.
	MaxAISearchLimit     = 50
	DefaultAISearchLimit = 20
	// The longest fields of one conversation of a result, in bytes:
	// title, snippet, cwd and worktree, the machine's name, a status and
	// a notice's detail. With the refs and the time, one conversation
	// encodes to at most about 64 KiB, every byte of it an escape at worst.
	MaxAITitle     = 512
	MaxAISnippet   = 1 << 10
	MaxAIPath      = 4 << 10
	MaxAIMachine   = 256
	MaxAIStatus    = 32
	MaxAIDetail    = 1 << 10
	MaxAINotices   = 32
	MaxAIRef       = 512
	MaxAIHarnesses = 8
	// MaxAISearchResult bounds the encoded result, its JSON object as
	// json.Marshal writes it: well below MaxMessage, so that the ok that
	// carries it, with its envelope, always fits. The answering side
	// leaves out the conversations at the end of a page that would pass
	// it, and the page's next goes on from the last one kept; the server
	// reads at most this much of the answer.
	MaxAISearchResult = 1 << 20
	// MaxAISearchEnv bounds AISearchEnv: the JSON of one AISearch, whose
	// text and cursor are 1 KiB each, escaped at most six times over.
	MaxAISearchEnv = 8 << 10
)

// AISearchEnv names the environment variable `devtools ai search-answer`
// reads its query from, as the JSON of one AISearch. It is the
// environment and not the argument vector so that other users of the
// machine, who can read every process's arguments, cannot read the query.
const AISearchEnv = "DEVTOOLS_AI_SEARCH"

// Harnesses an AISearch may name.
const (
	AIHarnessClaude = "claude"
	AIHarnessCodex  = "codex"
)

// AISearch is ai.search, a request: one page of the conversations of the
// answering machine, newest first. Text, when not blank, keeps those whose
// text holds it, case-insensitively; Harness ("", claude or codex) those
// that ran on it; LiveOnly those a host runs now. Limit is the most
// conversations of the page, 0 for DefaultAISearchLimit. Cursor, "" for
// the first page, is the Next of the page before.
type AISearch struct {
	Text     string `json:"text,omitempty"`
	Harness  string `json:"harness,omitempty"`
	LiveOnly bool   `json:"live_only,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
}

func (AISearch) Type() string { return TypeAISearch }

// Check reports what makes the request invalid before anything is read: a
// text or a cursor longer than 1 KiB, a limit outside 0 to
// MaxAISearchLimit, a harness other than claude or codex, or a NUL in any
// of them, which no environment can carry. Whether the cursor is one the
// index gave is the answering index's to check.
func (q AISearch) Check() error {
	switch {
	case len(q.Text) > MaxAISearchText:
		return errors.New("text is longer than 1 KiB")
	case len(q.Cursor) > MaxAISearchCursor:
		return errors.New("cursor is longer than 1 KiB")
	case q.Limit < 0 || q.Limit > MaxAISearchLimit:
		return errors.New("limit must be from 0 to 50")
	case q.Harness != "" && q.Harness != AIHarnessClaude && q.Harness != AIHarnessCodex:
		return errors.New("harness must be claude or codex")
	case strings.ContainsRune(q.Text, 0) || strings.ContainsRune(q.Cursor, 0) || strings.ContainsRune(q.Harness, 0):
		return errors.New("the query holds a NUL")
	}
	return nil
}

// PageLimit is the limit the page is cut to: Limit, or
// DefaultAISearchLimit for 0.
func (q AISearch) PageLimit() int {
	if q.Limit == 0 {
		return DefaultAISearchLimit
	}
	return q.Limit
}

// AISearchResult is the ok of ai.search: the answering machine's name for
// itself, one page of its conversations, the cursor of the next page (""
// when there is no more) and the notices of its sources. Its encoding is
// at most MaxAISearchResult bytes.
type AISearchResult struct {
	Machine       string           `json:"machine"`
	Conversations []AIConversation `json:"conversations"`
	Next          string           `json:"next,omitempty"`
	Notices       []AINotice       `json:"notices,omitempty"`
}

// AIConversation is one conversation of a result, in the shape of
// devtools ai list --json. Ref is devtools:<id> (a machine of an older
// build may also answer claude:<id> and codex:<id>, which the caller
// leaves out); Updated is RFC 3339 in UTC, to the nanosecond, as the
// cursor's position is; Parent is the ref of the conversation that spawned
// it, "" for none; Status is the host's last status, "" for none.
type AIConversation struct {
	Ref       string   `json:"ref"`
	Harnesses []string `json:"harnesses"`
	Title     string   `json:"title"`
	Snippet   string   `json:"snippet,omitempty"`
	Cwd       string   `json:"cwd"`
	Worktree  string   `json:"worktree"`
	Updated   string   `json:"updated"`
	Parent    string   `json:"parent,omitempty"`
	Live      bool     `json:"live"`
	Status    string   `json:"status,omitempty"`
}

// AINotice is one notice of a source: Source devtools, claude or codex;
// Kind failed (it could not be asked), cut (a bound stopped it) or skipped
// (it was not asked, as Codex is not on an answering machine); Detail the
// error or the bound, in the source's words.
type AINotice struct {
	Source string `json:"source"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}
