package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/handover"
	"devtools/internal/platform"
	"devtools/internal/proto"
)

// ai.search (capability ai-index; section 5 of docs/ai-plan.md, "The
// index" and "Search scopes", and section 2, "Machines"): one page of the
// conversations of devtools ai on this machine, for a caller on another
// machine (through the bridge, ssh as the same user) or on this one. The
// server reads no conversation itself, as import rule 1 keeps internal/ai
// out of it: it runs its own image,
//
//	<the devtools executable of the server> ai search-answer
//
// with the query as the JSON of the checked proto.AISearch in
// DEVTOOLS_AI_SEARCH and the state directory of devtools ai in
// DEVTOOLS_AI_STATE, and relays the one proto.AISearchResult it prints.
// Only the running image is run (aiExecutable), never Options.Program:
// the profile's link may point at a build without the command, or at
// nothing, by now. The server announces ai-index when it knows that image
// and its state directory of devtools ai (canSearchAI).
//
// The request is decoded and checked on the loop, so that a query out of
// its bounds is invalid before anything runs. The program runs off the
// loop, on a goroutine of its own: the loop never waits for a search. At
// most aiSearchAtOnce searches run at once, on all connections together;
// another is busy. Each runs at most aiSearchTimeout, its output is read up
// to MaxAISearchResult and a line break, and it is killed (its whole
// session, platform.RunCheck) when its deadline passes, its connection
// ends or the server stops. The answer is decoded, labelled with the
// server's host as its machine and checked against the bounds of proto
// again; an answer that passes any of them is refused as internal, not
// cut, as the answering side cuts already and one that does not is not
// the build it should be. The reply goes back through the loop, which
// alone sends on a connection. A live upgrade is busy while any search
// runs (upgrade.go, prepare): the new image would neither wait for nor
// kill a program it did not start.

// The bounds of ai.search on the server.
const (
	// aiSearchAtOnce is the most searches that run at the same time. A
	// search reads every conversation of the machine; two keep a caller's
	// next page from waiting on its last while bounding what remote
	// callers can make the machine do.
	aiSearchAtOnce = 2
	// maxAIUpdated bounds the time of one conversation of an answer, RFC
	// 3339 to the nanosecond in UTC, which takes 30 bytes.
	maxAIUpdated = 64
)

// The seams of the tests: how the program runs and how long it may take.
var (
	aiSearchRun     = platform.RunCheck
	aiSearchTimeout = 15 * time.Second
)

// envAICred names the credential of a conversation's MCP process
// (internal/ai/wire.EnvCred, which import rule 1 keeps out of here). A
// server started from inside a conversation could have it; the search
// never gets it.
const envAICred = "DEVTOOLS_AI_CRED"

// aiSearches are the searches that run, owned by the loop. A search stays
// in it from its start until its reply is on the loop, so a program that
// is still being killed counts against aiSearchAtOnce.
type aiSearches struct {
	running []*aiSearchJob
}

// aiSearchJob is one search that runs: its connection and the cancel of
// its program's context.
type aiSearchJob struct {
	cn     *conn
	cancel context.CancelFunc
}

func (a *aiSearches) add(j *aiSearchJob) { a.running = append(a.running, j) }

func (a *aiSearches) remove(j *aiSearchJob) {
	for i, x := range a.running {
		if x == j {
			a.running = append(a.running[:i:i], a.running[i+1:]...)
			return
		}
	}
}

// end kills the programs of the searches of cn, a connection that ended;
// their replies are dropped on the loop, cn being gone.
func (a *aiSearches) end(cn *conn) {
	for _, j := range a.running {
		if j.cn == cn {
			j.cancel()
		}
	}
}

// aiSearch answers ai.search, on the loop. Everything that refuses it is
// answered here, before the program starts; the program's answer comes
// later, posted back to the loop.
func (c *core) aiSearch(cn *conn, m proto.Msg) {
	if m.ID == 0 {
		return // a request sent as a notification: nobody waits for an answer
	}
	var q proto.AISearch
	if err := decode(m, &q); err != nil {
		c.Fail(cn, m.ID, err.Code, err.Text)
		return
	}
	if err := q.Check(); err != nil {
		c.Fail(cn, m.ID, proto.CodeInvalid, err.Error())
		return
	}
	query, err := json.Marshal(q)
	if err != nil || len(query) > proto.MaxAISearchEnv {
		// Check bounds the text and the cursor so that their JSON always
		// fits; this is a query Check let through by mistake.
		c.Fail(cn, m.ID, proto.CodeInvalid, "the query does not fit "+proto.AISearchEnv)
		return
	}
	exe, state := c.aiExecutable(), stateOf(c).aiState
	if exe == "" || state == "" {
		c.Fail(cn, m.ID, proto.CodeUnsupported, "this server does not know its own program or the state directory of devtools ai and cannot search")
		return
	}
	if len(c.searches.running) >= aiSearchAtOnce {
		c.Fail(cn, m.ID, proto.CodeBusy, fmt.Sprintf("%d searches run already", aiSearchAtOnce))
		return
	}

	s, id, host, limit := c.s, m.ID, c.host(), q.PageLimit()
	env := aiSearchEnv(s.checkEnv(), state, string(query))
	ctx, cancel := context.WithTimeout(context.Background(), aiSearchTimeout)
	job := &aiSearchJob{cn: cn, cancel: cancel}
	c.searches.add(job)
	// The loop is one of the server's goroutines, so the group cannot be
	// waited for to its end while this Add runs.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		go func() {
			select {
			case <-s.quit: // the server stops
				cancel()
			case <-ctx.Done():
			}
		}()
		out, runErr := aiSearchRun(ctx, exe, []string{"ai", "search-answer"}, env, proto.MaxAISearchResult+1)
		res, err := aiSearchAnswer(out, runErr, ctx.Err(), host, limit)
		s.post(func(c *core) {
			c.searches.remove(job)
			if cn.gone {
				return
			}
			if err != nil {
				c.Fail(cn, id, proto.CodeInternal, err.Error())
				return
			}
			c.Reply(cn, id, res)
		})
	}()
}

// aiSearchEnv is the environment of the program of a search: the server's
// (without the inventory of a handover, Server.checkEnv), without
// DEVTOOLS_PANE, which would make it a program of a pane it is not, and
// without any credential of a conversation; DEVTOOLS_AI_STATE is the state
// directory the server's panes run with, and DEVTOOLS_AI_SEARCH the query.
func aiSearchEnv(server []string, state, query string) []string {
	return ownEnv(server, state, proto.AISearchEnv, query)
}

// ownEnv is the environment of a program of the server's own image, with
// what it is asked in the variable name.
func ownEnv(server []string, state, name, value string) []string {
	env := make([]string, 0, len(server)+2)
	for _, kv := range server {
		have, _, _ := strings.Cut(kv, "=")
		switch have {
		case proto.EnvPane, envAICred, proto.AISearchEnv, proto.PushJobEnv, handover.EnvVar:
			continue
		}
		env = append(env, kv)
	}
	return append(withAIState(env, state), name+"="+value)
}

// aiSearchAnswer is the result of one run of the program: its output, the
// error of the run and the error of its context (a deadline that passed
// says so rather than the signal that ended the program). The result is
// labelled with host and checked against the bounds of proto, limit
// conversations at most.
func aiSearchAnswer(out []byte, runErr, ctxErr error, host string, limit int) (proto.AISearchResult, error) {
	var res proto.AISearchResult
	switch {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return res, fmt.Errorf("devtools ai search-answer did not answer within %v", aiSearchTimeout)
	case ctxErr != nil:
		return res, errors.New("the search was cancelled")
	case runErr != nil:
		return res, fmt.Errorf("devtools ai search-answer failed: %v", runErr)
	}
	out = bytes.TrimSuffix(out, []byte("\n"))
	if len(out) > proto.MaxAISearchResult {
		return res, fmt.Errorf("devtools ai search-answer printed more than %d bytes", proto.MaxAISearchResult)
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return proto.AISearchResult{}, fmt.Errorf("devtools ai search-answer printed no result: %v", err)
	}
	res.Machine = host
	if res.Conversations == nil {
		res.Conversations = []proto.AIConversation{}
	}
	if err := checkAISearchResult(res, limit); err != nil {
		return proto.AISearchResult{}, fmt.Errorf("the answer of devtools ai search-answer is out of bounds: %v", err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		return proto.AISearchResult{}, err
	}
	if len(b) > proto.MaxAISearchResult {
		return proto.AISearchResult{}, fmt.Errorf("the answer of devtools ai search-answer encodes to more than %d bytes", proto.MaxAISearchResult)
	}
	return res, nil
}

// checkAISearchResult reports the first field of r that passes its bound
// of proto, and a page of more than limit conversations.
func checkAISearchResult(r proto.AISearchResult, limit int) error {
	over := func(what string, s string, max int) error {
		if len(s) > max {
			return fmt.Errorf("%s is %d bytes, more than %d", what, len(s), max)
		}
		return nil
	}
	if len(r.Conversations) > limit {
		return fmt.Errorf("%d conversations, more than the %d asked for", len(r.Conversations), limit)
	}
	if len(r.Notices) > proto.MaxAINotices {
		return fmt.Errorf("%d notices, more than %d", len(r.Notices), proto.MaxAINotices)
	}
	errs := []error{
		over("the machine", r.Machine, proto.MaxAIMachine),
		over("the next cursor", r.Next, proto.MaxAISearchCursor),
	}
	for _, c := range r.Conversations {
		errs = append(errs,
			over("a ref", c.Ref, proto.MaxAIRef),
			over("a title", c.Title, proto.MaxAITitle),
			over("a snippet", c.Snippet, proto.MaxAISnippet),
			over("a cwd", c.Cwd, proto.MaxAIPath),
			over("a worktree", c.Worktree, proto.MaxAIPath),
			over("a time", c.Updated, maxAIUpdated),
			over("a parent", c.Parent, proto.MaxAIRef),
			over("a status", c.Status, proto.MaxAIStatus),
		)
		if len(c.Harnesses) > proto.MaxAIHarnesses {
			return fmt.Errorf("%d harnesses of one conversation, more than %d", len(c.Harnesses), proto.MaxAIHarnesses)
		}
		for _, h := range c.Harnesses {
			errs = append(errs, over("a harness", h, proto.MaxAIStatus))
		}
	}
	for _, n := range r.Notices {
		errs = append(errs,
			over("a notice's source", n.Source, proto.MaxAIStatus),
			over("a notice's kind", n.Kind, proto.MaxAIStatus),
			over("a notice's detail", n.Detail, proto.MaxAIDetail),
		)
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// selfExecutable is the file of the running image as the kernel names it,
// for a server that was not told Options.Self; the tests replace it.
var selfExecutable = func() (string, error) {
	if p := platform.RunningExecutable(); p != "" {
		return p, nil
	}
	return os.Executable()
}

// aiExecutable is the devtools a search runs: the file of the running
// image (Options.Self, else selfExecutable), whose build is the one that
// answers ai.search and so certainly has `ai search-answer`. Never
// Options.Program, the profile's link: a profile switched or rolled back
// while the server runs may point it at a build without the command, or
// at nothing. It is "" when the running image is not known, is not an
// absolute path, or is no longer the file the server runs (a store path
// collected, a local build replaced in place), and the server then does
// not search.
func (c *core) aiExecutable() string { return c.s.o.image() }

// image is aiExecutable for the server of o.
func (o Options) image() string {
	if self := o.Self; self.Path != "" {
		if !filepath.IsAbs(self.Path) || !runnable(self.Path) {
			return ""
		}
		if self.Ino != 0 {
			if id, err := platform.FileIdentity(self.Path); err != nil || !id.Same(self) {
				return ""
			}
		}
		return self.Path
	}
	if p, err := selfExecutable(); err == nil && filepath.IsAbs(p) && runnable(p) {
		return p
	}
	return ""
}

// runnable reports whether path is a regular file with an execute bit.
func runnable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// canSearchAI reports whether the server announces ai-index: it knows the
// running image (aiExecutable) and the state directory of devtools ai its
// panes run with.
func (c *core) canSearchAI() bool {
	return stateOf(c).aiState != "" && c.aiExecutable() != ""
}
