package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"devtools/internal/ai/harness"
)

// Listing, searching and reading Codex's threads (section 5 of the plan,
// "The index"): a short-lived `codex app-server` of the lister's own,
// asked with thread/list, thread/search and thread/read. Codex's own files,
// its sqlite index among them, are never read.
//
// What Codex 0.174.0 does, verified in P0 for thread/list and thread/read
// and taken from the schema for thread/search (section 5, "Codex
// limits"):
//
//   - thread/list filters on one cwd. It resolves the symlinks of a path
//     that exists, so /tmp/X and /private/tmp/X list the same threads, but
//     every thread comes back with the cwd it was started with; once the
//     directory is deleted only that exact spelling matches. The index
//     therefore makes each returned cwd canonical itself.
//   - A thread is listed only after its first turn.
//   - thread/read with includeTurns sends a deprecationNotice and still
//     answers with every turn and its items, in one line that grows with
//     the thread: 75.6 MB for 144 turns of 512 KiB items, past the line
//     bound. Read therefore reads the thread without its turns and pages
//     them with thread/turns/list, whose "full" turns are those
//     thread/read gives (verified on 0.174.0 against a synthetic rollout
//     in a scratch CODEX_HOME).
//
// The lister is a codec over a harness.Pipe like the driver: it starts no
// process itself (import rule 15).

// The bounds of a lister. Every call waits at most threadCallTimeout for
// its answer, and every write as long for the pipe: thread/search reads
// the text of every thread, which P0 did not time, so the bound is
// generous, and an app-server that has not answered, or not read its
// stdin, in half a minute is taken to hang and is cut. The pages and the
// limits bound what one List or Search collects; titleMax and snippetMax
// what one thread costs. readTurnPage, maxReadPages and maxReadBytes bound
// one Read: the turns asked for in one page, the pages it asks for, and
// the bytes of the answers it keeps, so that a Read holds at most
// maxReadBytes plus one line of the reader's bound.
const (
	threadCallTimeout = 30 * time.Second
	threadPage        = 100      // the threads asked for in one page
	maxThreadPages    = 64       // the pages one List or Search follows
	defaultThreads    = 100      // a Limit of 0
	maxThreads        = 1000     // the largest Limit
	maxSearchTerm     = 64 << 10 // the longest term thread/search/stream takes, in bytes
	titleMax          = 512
	snippetMax        = 1 << 10
	readTurnPage      = 16
	maxReadPages      = 512
	maxReadBytes      = 64 << 20
)

// ErrNoAnswer is the error of a call the app-server did not answer within
// its timeout; the app-server has then been cut.
var ErrNoAnswer = errors.New("codex: the app-server did not answer")

// Thread is one Codex thread as the lister reports it.
type Thread struct {
	ID string
	// Cwd is the working directory as Codex stored it: the spelling the
	// thread was started with, not the one a List asked for, and not made
	// canonical.
	Cwd string
	// Title is the name the user gave the thread or, without one, its
	// preview (the first user message), cut to titleMax bytes.
	Title   string
	Created time.Time // zero when Codex gave none
	Updated time.Time // zero when Codex gave none
	// Path is the rollout file of the thread, "" when Codex gave none. It
	// is for display only: the lister reads no file of Codex's.
	Path string
}

// ListQuery asks thread/list for threads.
type ListQuery struct {
	// Cwd is the one directory whose threads are listed, "" for every
	// directory. Codex compares it after resolving symlinks while it
	// exists, and as written after it is deleted.
	Cwd string
	// SearchTerm keeps the threads whose title holds it, "" for all.
	SearchTerm string
	// Limit is the most threads List returns: 0 is defaultThreads, and a
	// larger one than maxThreads is maxThreads.
	Limit int
	// Cursor continues an earlier List from the cursor it returned.
	Cursor string
}

// SearchQuery asks thread/search for threads.
type SearchQuery struct {
	// Term is matched against the full text of every thread; it must not
	// be blank or longer than maxSearchTerm bytes.
	Term string
	// Limit is the most hits Search returns: 0 is defaultThreads, and a
	// larger one than maxThreads is maxThreads.
	Limit int
	// Cursor continues an earlier Search from the cursor it returned.
	Cursor string
}

// SearchHit is one thread thread/search found, with the snippet of the
// text that matched, cut to snippetMax bytes.
type SearchHit struct {
	Thread  Thread
	Snippet string
}

// Threads is a running `codex app-server` that serves List, Search and
// Read, any number of times and from any goroutine, until Close.
//
// A reader goroutine reads stdout through the bounded line reader and
// hands every response to its call by id; notifications, whatever their
// method, are skipped, and a request of Codex's is refused, so that Codex
// does not wait for it. A line longer than the line bound fails every
// call that waits, since its id cannot be read. A stderr goroutine drains
// stderr. Every write is one whole line, under wmu, made on a goroutine of
// its own so that a call never blocks on a full pipe beyond its timeout.
// A line whose call has already returned when its turn at wmu comes is
// not written, and a write that has not ended within the timeout cuts the
// app-server, whether or not its call still waits: so the writes that
// queue behind a full pipe last at most a timeout past the first of them,
// and Codex never gets a request its caller gave up on before it was
// written.
type Threads struct {
	p           harness.Pipe
	timeout     time.Duration
	grace       time.Duration
	maxLine     int // the bound of the line reader
	version     string
	provisional bool

	wmu sync.Mutex // held while a line, or the closing of stdin, is written

	mu    sync.Mutex
	next  int64
	calls map[int64]chan callResult
	// ended is why a call fails at once: the reader has finished, the
	// lister was cut or closed. nil while it serves calls.
	ended error

	done       chan struct{} // closed when the reader has finished
	stderrDone chan struct{} // closed when stderr is drained
	closeOnce  sync.Once
}

// OpenThreads starts `codex app-server` in cwd with the environment env
// (nil lets the spawner use its own), asks initialize with the
// experimental API, and sends initialized. A version below MinVersion is
// refused with a *harness.VersionError, as Start refuses it. The spawner
// kills the app-server when ctx ends, so ctx must last as long as the
// lister; Close ends it before.
func OpenThreads(ctx context.Context, sp harness.Spawner, env []string, cwd string) (*Threads, error) {
	return openThreads(ctx, sp, env, cwd, threadBounds{timeout: threadCallTimeout, grace: exitGrace, maxLine: harness.MaxLine})
}

// threadBounds are the call timeout, the exit grace and the line bound of
// a lister, which the tests choose smaller; a maxLine of 0 is
// harness.MaxLine.
type threadBounds struct {
	timeout, grace time.Duration
	maxLine        int
}

// openThreads is OpenThreads with the bounds b.
func openThreads(ctx context.Context, sp harness.Spawner, env []string, cwd string, b threadBounds) (*Threads, error) {
	p, err := sp.Start(ctx, Argv(Program), env, cwd)
	if err != nil {
		return nil, err
	}
	t := &Threads{
		p: p, timeout: b.timeout, grace: b.grace, maxLine: b.maxLine,
		calls: map[int64]chan callResult{}, done: make(chan struct{}), stderrDone: make(chan struct{}),
	}
	go t.read()
	go t.drainStderr()
	fail := func(err error) (*Threads, error) {
		t.cut(err)
		t.Close()
		return nil, err
	}
	var init initializeResponse
	if err := t.call(ctx, methodInitialize, clientInitialize(""), &init); err != nil {
		return fail(err)
	}
	v, provisional, err := harness.CheckVersion(harness.Codex, init.UserAgent, MinVersion, TestedVersion)
	if err != nil {
		return fail(err)
	}
	t.version, t.provisional = v.String(), provisional
	line, err := notificationLine(methodInitialized)
	if err == nil {
		err = t.send(ctx, methodInitialized, line)
	}
	if err != nil {
		return fail(err)
	}
	return t, nil
}

// Version returns the version of Codex initialize reported.
func (t *Threads) Version() string { return t.version }

// Provisional reports whether that version is newer than TestedVersion.
func (t *Threads) Provisional() bool { return t.provisional }

// List calls thread/list, newest thread first, and follows its cursor
// until it has q.Limit threads, Codex has no more, or maxThreadPages pages
// are read. It returns the threads and the cursor that continues after
// them, "" when Codex has no more. Each page asks for at most threadPage
// threads; a page with more than the limit still wants is cut, and the
// cursor then continues after the whole page.
func (t *Threads) List(ctx context.Context, q ListQuery) ([]Thread, string, error) {
	limit := threadLimit(q.Limit)
	var out []Thread
	next, err := t.pages(ctx, q.Cursor, func(cursor *string) (*string, error) {
		var r threadListResponse
		params := threadListParams{Cwd: q.Cwd, SearchTerm: q.SearchTerm, Limit: min(limit-len(out), threadPage), Cursor: cursor}
		if err := t.call(ctx, methodThreadList, params, &r); err != nil {
			return nil, err
		}
		for _, e := range r.Data {
			if len(out) < limit {
				out = append(out, e.thread())
			}
		}
		return r.NextCursor, nil
	}, func() bool { return len(out) >= limit })
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// Search calls thread/search for q.Term, which Codex matches against the
// full text of every thread, and follows its cursor from q.Cursor until
// it has q.Limit hits, Codex has no more, or maxThreadPages pages are
// read. It returns the hits and the cursor that continues after them, ""
// when Codex has no more: a caller that keeps only some of the hits (the
// index keeps those of one scope) goes on from there. An empty term, or
// one longer than maxSearchTerm bytes, is refused before anything is sent.
func (t *Threads) Search(ctx context.Context, q SearchQuery) ([]SearchHit, string, error) {
	if strings.TrimSpace(q.Term) == "" {
		return nil, "", errors.New("codex: searching threads for nothing")
	}
	if len(q.Term) > maxSearchTerm {
		return nil, "", fmt.Errorf("codex: a search term of %d bytes, longer than %d", len(q.Term), maxSearchTerm)
	}
	limit := threadLimit(q.Limit)
	var out []SearchHit
	next, err := t.pages(ctx, q.Cursor, func(cursor *string) (*string, error) {
		var r threadSearchResponse
		params := threadSearchParams{SearchTerm: q.Term, Limit: min(limit-len(out), threadPage), Cursor: cursor}
		if err := t.call(ctx, methodThreadSearch, params, &r); err != nil {
			return nil, err
		}
		for _, e := range r.Data {
			if len(out) < limit {
				out = append(out, SearchHit{Thread: e.Thread.thread(), Snippet: cutText(e.Snippet, snippetMax)})
			}
		}
		return r.NextCursor, nil
	}, func() bool { return len(out) >= limit })
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// pages calls page with cursor first (nil when ""), then with each cursor
// Codex returns, until full reports true, Codex returns no cursor or the
// one it was given, or maxThreadPages pages are read. It returns the
// cursor after the last page read, "" when Codex has no more.
func (t *Threads) pages(ctx context.Context, cursor string, page func(*string) (*string, error), full func() bool) (string, error) {
	for range maxThreadPages {
		var at *string
		if cursor != "" {
			at = &cursor
		}
		next, err := page(at)
		if err != nil {
			return "", err
		}
		if next == nil || *next == "" || *next == cursor {
			return "", nil
		}
		cursor = *next
		if full() {
			break
		}
	}
	return cursor, nil
}

// threadLimit is the number of threads a List or Search returns at most.
func threadLimit(n int) int {
	switch {
	case n <= 0:
		return defaultThreads
	case n > maxThreads:
		return maxThreads
	}
	return n
}

// Read calls thread/read for the thread without its turns, then pages
// its turns, oldest first, with thread/turns/list, and returns the thread
// and its items in order, each mapped as the driver maps a live item
// (items.go) and with the id of its turn. An item that ended keeps the
// state its status gives; one still in progress is running while its turn
// runs in another app-server and interrupted once the turn has ended
// otherwise (P0 saw an interrupted turn keep only its userMessage). The
// user items hold their text as Codex stored it, a catch-up block the
// driver put before a message included.
//
// A page asks for readTurnPage turns. One whose answer is longer than the
// line bound is asked again one turn at a time, and so is every page after
// it; a single turn longer than the bound is asked for without its items,
// so that the turns after it are still read, and the read is cut. Read
// also stops, cut, after maxReadPages pages or once the answers it kept
// reach maxReadBytes. cut reports that the items do not reach the
// thread's last turn, or miss the items of a turn.
func (t *Threads) Read(ctx context.Context, threadID string) (thread Thread, items []harness.Item, cut bool, err error) {
	thread, err = t.Thread(ctx, threadID)
	if err != nil {
		return Thread{}, nil, false, err
	}
	var turns []threadTurn
	cut, err = pageTurns(ctx, t.call, threadID, sortAscending, func(page []threadTurn) bool {
		turns = append(turns, page...)
		return false
	})
	if err != nil {
		return Thread{}, nil, false, err
	}
	return thread, turnItems(turns), cut, nil
}

// ReadNewest reads the thread as Read does, but pages its turns newest
// first (sortDirection "desc") and stops once enough says it has had
// enough of them: enough gets the items of each page, in the order of the
// conversation, before the next page is asked for. It returns the items
// of the pages it read in the order of the conversation, so that a thread
// longer than the bounds of a Read (maxReadPages, maxReadBytes) still
// gives its newest turns rather than its oldest. cut reports that the
// items do not reach back to the thread's first turn, or miss the items
// of a turn longer than the line bound.
func (t *Threads) ReadNewest(ctx context.Context, threadID string, enough func([]harness.Item) bool) (thread Thread, items []harness.Item, cut bool, err error) {
	thread, err = t.Thread(ctx, threadID)
	if err != nil {
		return Thread{}, nil, false, err
	}
	// pages holds the pages read, newest first, each in the order of the
	// conversation.
	var pages [][]threadTurn
	cut, err = pageTurns(ctx, t.call, threadID, sortDescending, func(page []threadTurn) bool {
		page = slices.Clone(page)
		slices.Reverse(page)
		pages = append(pages, page)
		return enough(turnItems(page))
	})
	if err != nil {
		return Thread{}, nil, false, err
	}
	var turns []threadTurn
	for _, p := range slices.Backward(pages) {
		turns = append(turns, p...)
	}
	return thread, turnItems(turns), cut, nil
}

// Thread calls thread/read for the thread alone, without its turns: what
// a caller that needs only the thread's id and cwd asks, at the cost of
// one call whatever the length of the thread.
func (t *Threads) Thread(ctx context.Context, threadID string) (Thread, error) {
	if threadID == "" {
		return Thread{}, errors.New("codex: reading a thread without an id")
	}
	var r threadReadResponse
	if err := t.call(ctx, methodThreadRead, threadReadParams{ThreadID: threadID}, &r); err != nil {
		return Thread{}, err
	}
	return r.Thread.thread(), nil
}

// caller makes one call of an app-server and decodes its result into
// result: Threads.call on the lister's own app-server, Session.decodeCall
// on a session's (AgentTranscript). A line longer than the reader's bound
// fails the calls that wait with a *harness.LineTooLongError in both.
type caller func(ctx context.Context, method string, params, result any) error

// pageTurns pages the turns of the thread with thread/turns/list in the
// direction dir, through call, giving each page to fn, until fn returns
// true, the pages end, or a bound of a Read stops it (see Read):
// maxReadPages pages, or maxReadBytes of answers. A page longer than the
// line bound is asked again one turn at a time, and so is every page after
// it; a single turn longer than the bound is given without its items. cut
// reports that the pages did not reach the last turn in dir, or that a
// turn lost its items.
func pageTurns(ctx context.Context, call caller, threadID, dir string, fn func([]threadTurn) bool) (cut bool, err error) {
	var (
		cursor *string
		kept   int
		limit  = readTurnPage
	)
	for range maxReadPages {
		page, n, err := turnsPage(ctx, call, threadID, cursor, limit, dir, itemsFull)
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			if limit > 1 {
				limit = 1
				continue
			}
			page, n, err = turnsPage(ctx, call, threadID, cursor, 1, dir, itemsNotLoaded)
			cut = true
		}
		if err != nil {
			return false, err
		}
		kept += n
		last := page.NextCursor == nil || *page.NextCursor == "" || (cursor != nil && *page.NextCursor == *cursor)
		if fn(page.Data) && !last {
			return true, nil
		}
		if last {
			return cut, nil
		}
		cursor = page.NextCursor
		if kept >= maxReadBytes {
			break
		}
	}
	return true, nil
}

// turnsPage asks thread/turns/list for limit turns of the thread from
// cursor in the direction dir, and returns the page and the bytes of its
// answer.
func turnsPage(ctx context.Context, call caller, threadID string, cursor *string, limit int, dir, view string) (threadTurnsResponse, int, error) {
	var raw json.RawMessage
	params := threadTurnsParams{ThreadID: threadID, Limit: limit, SortDirection: dir, ItemsView: view, Cursor: cursor}
	if err := call(ctx, methodThreadTurns, params, &raw); err != nil {
		return threadTurnsResponse{}, 0, err
	}
	var page threadTurnsResponse
	if err := json.Unmarshal(raw, &page); err != nil {
		return threadTurnsResponse{}, 0, fmt.Errorf("codex: the answer to %s: %w", methodThreadTurns, err)
	}
	return page, len(raw), nil
}

// turnItems maps the items of the turns thread/read returned.
func turnItems(turns []threadTurn) []harness.Item {
	var out []harness.Item
	for _, turn := range turns {
		ended := turn.Status != statusInProgress
		for _, c := range turn.Items {
			it := mapItem(c, turn.ID, ended)
			if ended && c.Status == statusInProgress {
				it.State = harness.ItemInterrupted
			}
			out = append(out, it)
		}
	}
	return out
}

// thread is the Thread of a thread as Codex describes it.
func (e threadInfo) thread() Thread {
	th := Thread{ID: e.ID, Cwd: e.Cwd, Title: e.Preview, Path: deref(e.Path)}
	if e.Name != nil && strings.TrimSpace(*e.Name) != "" {
		th.Title = *e.Name
	}
	th.Title = cutText(th.Title, titleMax)
	if e.CreatedAt > 0 {
		th.Created = time.Unix(e.CreatedAt, 0)
	}
	if e.UpdatedAt > 0 {
		th.Updated = time.Unix(e.UpdatedAt, 0)
	}
	return th
}

// call sends a request and decodes its result into result. It waits at
// most the lister's timeout: an app-server that has not answered by then
// is cut, and the call returns ErrNoAnswer. A ctx that has ended sends
// nothing; one that ends first returns its error and leaves the
// app-server running: the request is not written if it was still queued,
// and the answer that comes later is dropped.
func (t *Threads) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	if t.ended != nil {
		err := t.ended
		t.mu.Unlock()
		return err
	}
	t.next++
	id := t.next
	line, err := requestLine(id, method, params)
	if err != nil {
		t.mu.Unlock()
		return err
	}
	answer := make(chan callResult, 1)
	t.calls[id] = answer
	t.mu.Unlock()
	defer t.forget(id)

	timer := time.NewTimer(t.timeout)
	defer timer.Stop()
	wrote := t.write(ctx, line)
	for {
		select {
		case r := <-answer:
			if r.err != nil {
				if rpc, ok := r.err.(*RPCError); ok {
					rpc.Method = method
				}
				return r.err
			}
			if err := json.Unmarshal(r.result, result); err != nil {
				return fmt.Errorf("codex: the answer to %s: %w", method, err)
			}
			return nil
		case err := <-wrote:
			if err != nil {
				return fmt.Errorf("codex: writing %s: %w", method, err)
			}
			wrote = nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			err := fmt.Errorf("%w %s within %v", ErrNoAnswer, method, t.timeout)
			t.cut(err)
			return err
		}
	}
}

// send writes a notification and waits for the write; write bounds it by
// the lister's timeout.
func (t *Threads) send(ctx context.Context, method string, line []byte) error {
	select {
	case err := <-t.write(ctx, line):
		if err != nil {
			return fmt.Errorf("codex: writing %s: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// write writes one line on a goroutine of its own and returns the channel
// its error arrives on. The line waits for wmu; it is not written when ctx
// has ended by then, since its caller has returned, nor once the lister
// has ended. A write that has not returned within the lister's timeout,
// a full pipe that Codex does not read, cuts the app-server, which ends
// the write and every one queued behind it.
func (t *Threads) write(ctx context.Context, line []byte) <-chan error {
	done := make(chan error, 1)
	go func() {
		t.wmu.Lock()
		defer t.wmu.Unlock()
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		t.mu.Lock()
		ended := t.ended
		t.mu.Unlock()
		if ended != nil {
			done <- ended
			return
		}
		watchdog := time.AfterFunc(t.timeout, func() {
			t.cut(fmt.Errorf("%w: a write did not end within %v", ErrNoAnswer, t.timeout))
		})
		_, err := t.p.Write(line)
		watchdog.Stop()
		if err != nil {
			t.mu.Lock()
			if t.ended != nil {
				err = t.ended // the write failed because the lister was cut or closed
			}
			t.mu.Unlock()
		}
		done <- err
	}()
	return done
}

// forget drops a call that has returned; its answer, if it comes, is then
// dropped by the reader.
func (t *Threads) forget(id int64) {
	t.mu.Lock()
	delete(t.calls, id)
	t.mu.Unlock()
}

// cut ends an app-server that does not answer: it is killed and the pipes
// are closed, since a process it started may hold its stdout. Every call
// after it fails with err.
func (t *Threads) cut(err error) {
	t.mu.Lock()
	if t.ended == nil {
		t.ended = err
	}
	t.mu.Unlock()
	t.p.Kill()
	t.p.Close()
}

// read hands each response on stdout to its call, until stdout ends; then
// every call still waiting fails with harness.ErrClosed.
func (t *Threads) read() {
	defer close(t.done)
	lr := harness.NewLineReader(t.p, t.maxLine)
	for {
		line, err := lr.Next()
		var long *harness.LineTooLongError
		if errors.As(err, &long) {
			t.failCalls(fmt.Errorf("codex: an answer of the app-server was skipped: %w", err))
			continue
		}
		if err != nil {
			break
		}
		t.handle(line)
	}
	t.mu.Lock()
	if t.ended == nil {
		t.ended = harness.ErrClosed
	}
	t.mu.Unlock()
	t.failCalls(harness.ErrClosed)
}

// handle takes one line of stdout. A line that is not a JSON-RPC message
// and every notification are skipped: the lister runs no turn, so what
// Codex announces (remoteControl/status/changed, deprecationNotice and
// others) does not concern it.
func (t *Threads) handle(line []byte) {
	var m rpcMessage
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && len(m.ID) > 0:
		if line, err := errorLine(m.ID, codeMethodNotFound, "devtools ai only lists threads"); err == nil {
			t.write(context.Background(), line)
		}
	case m.Method == "" && len(m.ID) > 0:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		t.mu.Lock()
		answer := t.calls[id]
		delete(t.calls, id)
		t.mu.Unlock()
		if answer == nil {
			return
		}
		r := callResult{result: m.Result}
		if m.Error != nil {
			r.err = &RPCError{Code: m.Error.Code, Message: m.Error.Message}
		}
		answer <- r
	}
}

// failCalls fails every call that waits for an answer.
func (t *Threads) failCalls(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, answer := range t.calls {
		answer <- callResult{err: err}
		delete(t.calls, id)
	}
}

// drainStderr reads stderr to its end, so that Codex never blocks on it;
// the lister has no use for what Codex writes there.
func (t *Threads) drainStderr() {
	defer close(t.stderrDone)
	if r := t.p.Stderr(); r != nil {
		io.Copy(io.Discard, r)
	}
}

// Close ends the app-server: stdin is closed after the lines already
// written, and Codex exits on that EOF (P0: within about 40 ms). One that
// has not closed its output and exited within exitGrace is killed, and the
// pipes are closed when a process it started still holds them exitGrace
// after that. Calls still waiting fail with harness.ErrClosed, later ones
// at once. Close returns once the app-server is reaped, or its pipes are
// closed; how it exited does not matter. Close may be called more than
// once.
func (t *Threads) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		if t.ended == nil {
			t.ended = harness.ErrClosed
		}
		t.mu.Unlock()
		go func() {
			t.wmu.Lock()
			defer t.wmu.Unlock()
			t.p.CloseWrite()
		}()
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			<-t.done
			<-t.stderrDone
			t.p.Wait()
		}()
		endWithin(exited, t.grace, func() { t.p.Kill() }, t.p)
		t.p.Close()
	})
	return nil
}
