// Package peers searches the conversations of other machines (section 2
// of docs/ai-plan.md, "Machines": search across machines is opt-in, per
// query). It asks the devtools server of every machine of the config's
// `machine` lines for one page of that machine's conversations, through
// the request ai.search of capability ai-index (proto.AISearch), and
// returns each machine's page as a page of internal/ai/index, labelled
// with the name the config gives the machine, for index.Merge.
//
// The caller dials the machines itself, as the fleet of a window does,
// over the shared ssh connections of the state directory; this machine's
// server is not involved. Every machine is dialed at once, each over a
// link of its own, with a one-shot hello that claims ai-index (Hello). A
// machine whose welcome lacks ai-index runs an older build: nothing is
// sent to it, and it is skipped as NoIndex. A machine that cannot be
// reached, that has no devtools or no server, that speaks another
// protocol or whose ssh refuses the login is skipped with the reason of
// its failure.
//
// Only an ok that holds a list of conversations, empty or not, answers
// ai.search; an err is a refusal, and every other reply with the
// request's id (a named reply of another request, an ok without the
// list) is Protocol.
//
// A machine's page may hold fewer conversations than the limit and still
// have more: its server leaves out of a page what would pass the bound of
// the wire (index.ToWire). Search then asks the machine again over the
// same link, from the page's next, for as many as are missing, until the
// page holds the limit, has no more or a page adds nothing, all within
// the machine's Wait. A continuation that fails keeps the conversations
// that came before it and the next of the last page, which bounds a merge
// (index.Merge) at its last conversation.
//
// Each machine is bounded by Options.Wait, the dial and the answers
// together (DefaultWait when 0): a machine that has not answered by then
// is skipped as Timeout and the others are not held up by it. A dial that
// is cut is then waited for until it has stopped, at most
// Options.CloseWait (DefaultCloseWait when 0): the ssh dialer kills its
// ssh when its context ends and returns once it is reaped, so that a
// command that exits as soon as Search returned, as one a signal stopped
// does, leaves no ssh behind it. Search returns once every machine has
// answered or was cut, so it takes at most Wait plus CloseWait, plus what
// a link takes to close.
//
// Every link Search opens is closed before Search returns; a link whose
// dial returns only after CloseWait is closed when it returns.
//
// What another machine answers is untrusted: index.FromWire bounds and
// strips every text of it and drops a conversation whose ref or time does
// not parse; the text of a refusal is cut to MaxDetail and stripped of
// its control characters here.
//
// The package imports proto, remote and internal/ai/index only of
// devtools (import rule 14: nothing under internal/ai imports mux,
// backend, the server, the client or the hub).
package peers

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"devtools/internal/ai/index"
	"devtools/internal/proto"
	"devtools/internal/remote"
)

// DefaultWait is the Wait of Options of 0: how long one machine has to
// be dialed and to answer. The answering machine's server gives its own
// search 15 s (server/aisearch.go), so 20 s leaves a dial over a shared
// connection the rest; a new ssh login that asks the user for a touch
// counts against it too.
const DefaultWait = 20 * time.Second

// DefaultCloseWait is the CloseWait of Options of 0: how long a dial
// that Wait cut is given to stop. The ssh dialer kills its ssh as soon as
// its context ends and returns once the process is reaped, a moment
// later, or after at most 3 s when something ssh started holds its pipes
// (remote's wait and WaitDelay); 5 s covers that with room.
const DefaultCloseWait = 5 * time.Second

// MaxDetail bounds Answer.Skipped, in bytes.
const MaxDetail = 256

// requestID is the id of the first request of every link; each request
// that continues a page cut short takes the next one.
const requestID = 1

// SkipReason says why a machine's conversations are not in its Answer.
type SkipReason string

const (
	// NoIndex: the machine's server lacks ai-index, an older build;
	// nothing was sent to it.
	NoIndex SkipReason = "no-index"
	// NeedsLogin: no shared ssh connection to the machine is open, and
	// Options.Login was off, so a new ssh login was not started.
	NeedsLogin SkipReason = "login"
	// The reasons of remote.Failure, as the dial or the link gave them.
	Unreachable  SkipReason = "unreachable"
	NoDevtools   SkipReason = "no-devtools"
	NoServer     SkipReason = "no-server"
	Incompatible SkipReason = "incompatible"
	Auth         SkipReason = "auth"
	HostKey      SkipReason = "host-key"
	// Protocol: the machine answered something that is not the answer
	// of ai.search, or the link failed as remote.Protocol.
	Protocol SkipReason = "protocol"
	// Refused: the machine's server answered ai.search with an error
	// (busy, internal, invalid); Skipped holds its code and text.
	Refused SkipReason = "refused"
	// Timeout: the machine was not dialed, or did not answer, within
	// Options.Wait.
	Timeout SkipReason = "timeout"
	// Cancelled: the context of Search ended first.
	Cancelled SkipReason = "cancelled"
)

// Options configure Search.
type Options struct {
	// Dialer opens the links; its hello should be Hello's.
	Dialer remote.Dialer
	// Machines are the names of the config's machine lines, in their
	// order; a name given twice is asked once.
	Machines []string
	// Login says whether a dial may start a new ssh login, which may ask
	// the user: true when a person runs the search, false in the
	// background (remote.Dialer).
	Login bool
	// Wait bounds each machine, the dial and the answer together;
	// 0 is DefaultWait.
	Wait time.Duration
	// CloseWait bounds how long a machine whose dial was cut at Wait is
	// waited for until that dial has stopped (its ssh killed and reaped);
	// 0 is DefaultCloseWait.
	CloseWait time.Duration
}

// Answer is what one machine gave: its page, or why it gave none.
type Answer struct {
	// Machine is the name of the config's machine line.
	Machine string
	// Result is the machine's page, every result labelled Machine; empty
	// when the machine was skipped.
	Result index.Results
	// Skipped is one line on why the machine was skipped, "" when it
	// answered; at most MaxDetail bytes, without control characters.
	Skipped string
	// Reason is why the machine was skipped, "" when it answered.
	Reason SkipReason
}

// Searched reports whether the machine answered.
func (a Answer) Searched() bool { return a.Reason == "" }

// Hello is the hello of the links of Search: a one-shot that claims
// ai-index, of the build version. The dialer marks it remote on its way
// to another machine.
func Hello(version string) proto.Hello {
	return proto.Hello{
		Gen:     proto.Gen,
		Version: version,
		Caps:    []string{proto.CapAIIndex},
		Kind:    proto.KindOneshot,
		Remote:  true,
	}
}

// Search asks every machine of o for the page q, all at once, and returns
// one Answer per machine in the order of o.Machines. It returns when every
// machine has answered or was cut at o.Wait, or when ctx ends.
func Search(ctx context.Context, o Options, q proto.AISearch) []Answer {
	wait, closeWait := o.Wait, o.CloseWait
	if wait <= 0 {
		wait = DefaultWait
	}
	if closeWait <= 0 {
		closeWait = DefaultCloseWait
	}
	var machines []string
	for _, m := range o.Machines {
		if !slices.Contains(machines, m) {
			machines = append(machines, m)
		}
	}
	answers := make([]Answer, len(machines))
	var wg sync.WaitGroup
	for i, m := range machines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = ask(ctx, o.Dialer, m, o.Login, wait, closeWait, q)
		}()
	}
	wg.Wait()
	return answers
}

// dialed is what one Dial returned.
type dialed struct {
	link remote.Link
	f    *remote.Failure
}

// ask dials machine, sends q and waits for the answer, continuing a page
// cut short, all within wait; a dial that wait cuts is given closeWait to
// stop.
func ask(parent context.Context, d remote.Dialer, machine string, login bool, wait, closeWait time.Duration, q proto.AISearch) Answer {
	ctx, cancel := context.WithTimeout(parent, wait)
	defer cancel()
	cut := func() Answer {
		if parent.Err() != nil {
			return skip(machine, Cancelled, "the search was stopped")
		}
		return skip(machine, Timeout, "no answer within "+wait.String())
	}

	// The dial runs on its own so that the bound holds even for a dial
	// that is slow to see its context end. A dial that is cut was told to
	// stop by its context, and is waited for until it has, within
	// closeWait; a link it returns after that is closed then.
	got := make(chan dialed, 1)
	go func() {
		l, f := d.Dial(ctx, machine, login)
		got <- dialed{l, f}
	}()
	var dl dialed
	select {
	case dl = <-got:
	case <-ctx.Done():
		closeLate := func(late dialed) {
			if late.link != nil {
				late.link.Close()
			}
		}
		select {
		case late := <-got:
			closeLate(late)
		case <-time.After(closeWait):
			go func() { closeLate(<-got) }()
		}
		return cut()
	}
	if dl.f != nil {
		if ctx.Err() != nil && dl.f.Reason == remote.Unreachable {
			return cut() // the dial ended because the bound did
		}
		return failed(machine, dl.f)
	}
	if dl.link == nil {
		return skip(machine, Protocol, "the dial gave no connection")
	}
	l := dl.link
	defer l.Close()

	if !slices.Contains(l.Welcome().Caps, proto.CapAIIndex) {
		return skip(machine, NoIndex, "the devtools server there cannot search conversations")
	}
	limit := q.PageLimit()
	var page index.Results
	for id := uint64(requestID); ; id++ {
		res, fail := search(ctx, machine, l, id, q, cut)
		if fail != nil {
			if id == requestID {
				return *fail
			}
			break // the pages before stand, with the next of the last
		}
		more := index.FromWire(res, machine)
		if id == requestID {
			page = more
		} else {
			page.Items = append(page.Items, more.Items...)
			page.Next = more.Next
			for _, n := range more.Notices {
				if !slices.Contains(page.Notices, n) && len(page.Notices) < proto.MaxAINotices {
					page.Notices = append(page.Notices, n)
				}
			}
		}
		// A page is continued while the machine sent anything, not only
		// what FromWire kept: an older devtools there may fill a page with
		// the sessions of Claude Code and Codex, which are dropped, and
		// still have conversations after them. A next that does not move
		// ends it; the bound of ctx ends a machine that never stops.
		if more.Next == "" || more.Next == q.Cursor || len(res.Conversations) == 0 || len(page.Items) >= limit {
			break
		}
		// The machine's own next goes back to it unchanged.
		q.Cursor, q.Limit = more.Next, limit-len(page.Items)
		if q.Check() != nil {
			break
		}
	}
	return Answer{Machine: machine, Result: page}
}

// search sends q over l as the request id and waits for its answer, until
// ctx ends: the result of an ok that holds a list of conversations, or
// the Answer of a machine skipped, that of cut when ctx ended first.
func search(ctx context.Context, machine string, l remote.Link, id uint64, q proto.AISearch, cut func() Answer) (proto.AISearchResult, *Answer) {
	fail := func(a Answer) (proto.AISearchResult, *Answer) { return proto.AISearchResult{}, &a }
	if err := l.Send(proto.Request(id, q)); err != nil {
		return fail(ended(machine, l))
	}
	for {
		select {
		case m, ok := <-l.Recv():
			if !ok {
				return fail(ended(machine, l))
			}
			if m.ID != id {
				continue // a notification, which a one-shot need not read
			}
			switch m.T {
			case proto.TypeOK:
			case proto.TypeErr:
				r, _ := proto.AsReply(m)
				return fail(skip(machine, Refused, r.Code+": "+r.Text))
			default:
				// proto.AsReply takes a named reply (state.snapshot,
				// view.ok) for a success: it answers another request.
				return fail(skip(machine, Protocol, "the server answered ai.search with "+m.T))
			}
			var res proto.AISearchResult
			if err := m.Decode(&res); err != nil {
				return fail(skip(machine, Protocol, "the answer of ai.search does not decode: "+err.Error()))
			}
			// The list is there even when nothing matched: an ok without
			// it is not the answer of ai.search.
			if res.Conversations == nil {
				return fail(skip(machine, Protocol, "the answer of ai.search has no list of conversations"))
			}
			return res, nil
		case <-ctx.Done():
			return fail(cut())
		}
	}
}

// ended is the Answer of a link that ended before its answer came.
func ended(machine string, l remote.Link) Answer {
	if f := l.Err(); f != nil {
		return failed(machine, f)
	}
	return skip(machine, Unreachable, "the connection ended before the answer")
}

// failed is the Answer of a classified failure: its reason, and its line
// for the user.
func failed(machine string, f *remote.Failure) Answer {
	reason := Protocol
	switch f.Reason {
	case remote.NeedsLogin:
		reason = NeedsLogin
	case remote.Unreachable:
		reason = Unreachable
	case remote.NoDevtools:
		reason = NoDevtools
	case remote.NoServer:
		reason = NoServer
	case remote.Incompatible:
		reason = Incompatible
	case remote.Auth:
		reason = Auth
	case remote.HostKey:
		reason = HostKey
	}
	return skip(machine, reason, f.Error())
}

func skip(machine string, reason SkipReason, detail string) Answer {
	return Answer{Machine: machine, Result: index.Results{Items: []index.Result{}}, Reason: reason, Skipped: oneLine(detail)}
}

// oneLine is s as one line of at most MaxDetail bytes: invalid UTF-8
// replaced, every control character a space, cut on a rune boundary.
func oneLine(s string) string {
	s = strings.ToValidUTF8(s, string(utf8.RuneError))
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) <= MaxDetail {
		return s
	}
	n := MaxDetail
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
