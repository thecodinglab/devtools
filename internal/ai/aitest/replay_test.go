package aitest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"devtools/internal/ai/harness"
)

// recorder stands in for the test in the tests of Replay's failures: it
// keeps what Replay reports instead of failing the real test. Cleanup and
// everything else go to the real test.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	errs []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

func (r *recorder) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errs) > 0
}

func (r *recorder) messages() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.errs, "\n")
}

func parse(t *testing.T, lines ...string) *Transcript {
	t.Helper()
	tr, err := Parse("test.ndjson", strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func start(t *testing.T, r *Replay) *Pipe {
	t.Helper()
	p, err := r.Start(context.Background(), []string{"claude", "-p"}, []string{"HOME=/h"}, "/w")
	if err != nil {
		t.Fatal(err)
	}
	return p.(*Pipe)
}

// readLine reads one line of the harness's stdout, or fails after a while.
func readLine(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	type res struct {
		s   string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := br.ReadString('\n')
		ch <- res{s, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("reading stdout: %v (%q)", r.err, r.s)
		}
		return strings.TrimSuffix(r.s, "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("no line on stdout")
	}
	return ""
}

func TestReplayPlaysHarnessLinesBetweenTheClientLinesItExpects(t *testing.T) {
	tr := parse(t,
		`# {"argv":["claude","-p"]}`,
		`> {"type":"control_request","request_id":"req_0001","request":{"subtype":"initialize"}}`,
		`< {"type":"control_response","response":{"request_id":"req_0001"}}`,
		`# stderr warming up`,
		`# {"pace":"1ms"}`,
		`< {"type":"system","session_id":"00000000-0000-4000-8000-000000000004"}`,
		`> {"type":"control_request","request_id":"req_0002","request":{"subtype":"interrupt"}}`,
		`< {"type":"control_response","response":{"request_id":"req_0002"}}`,
		`# {"exit":1}`,
	)
	r := NewReplay(t, tr)
	p := start(t, r)
	if p.Pid() != 4000 || p.Argv()[0] != "claude" || p.Dir() != "/w" || p.Env()[0] != "HOME=/h" {
		t.Fatalf("pid %d argv %q dir %q env %q", p.Pid(), p.Argv(), p.Dir(), p.Env())
	}
	ctx := context.Background()

	// Nothing is written before the first client line.
	next, err := r.Next(ctx)
	if err != nil || next.N != 2 || !strings.Contains(next.Text, `"initialize"`) {
		t.Fatalf("Next = %+v, %v", next, err)
	}
	if _, err := io.WriteString(p, `{"type":"control_request","request_id":"A","request":{"subtype":"initialize"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(p)
	if got := readLine(t, br); got != `{"type":"control_response","response":{"request_id":"A"}}` {
		t.Fatalf("the answer carries %s", got)
	}
	if got := readLine(t, br); !strings.Contains(got, `"session_id"`) {
		t.Fatalf("second line %s", got)
	}

	// The next client line is reported once every harness line before it
	// has been read, with the ids bound so far in place.
	next, err = p.Next(ctx)
	if err != nil || next.N != 7 || !strings.Contains(next.Text, `"req_0002"`) {
		t.Fatalf("Next = %+v, %v", next, err)
	}
	// A line may arrive in pieces.
	io.WriteString(p, `{"type":"control_request","request_id":"B",`)
	io.WriteString(p, `"request":{"subtype":"interrupt"}}`+"\n")
	if got := readLine(t, br); got != `{"type":"control_response","response":{"request_id":"B"}}` {
		t.Fatalf("the interrupt's answer carries %s", got)
	}
	if _, err := p.Next(ctx); err != io.EOF {
		t.Fatalf("Next after the last client line: %v", err)
	}
	p.CloseWrite()
	if rest, err := io.ReadAll(br); err != nil || len(rest) != 0 {
		t.Fatalf("after the last line: %q, %v", rest, err)
	}
	if b, _ := io.ReadAll(p.Stderr()); string(b) != "warming up\n" {
		t.Fatalf("stderr %q", b)
	}
	var exit *harness.ExitError
	if err := p.Wait(); !errors.As(err, &exit) || exit.Code != 1 {
		t.Fatalf("Wait = %v, want exit code 1", err)
	}
	if w := p.Written(); len(w) != 2 {
		t.Fatalf("written %q", w)
	}
}

func TestReplayFailsOnAClientLineItDoesNotExpect(t *testing.T) {
	tr := parse(t,
		`> {"type":"user","message":{"role":"user","content":"hi"}}`,
		`< {"type":"result"}`,
	)
	rec := &recorder{TB: t}
	r := NewReplay(rec, tr)
	p := start(t, r)
	_, err := io.WriteString(p, `{"type":"user","message":{"role":"user","content":"bye"}}`+"\n")
	if !errors.Is(err, ErrBroken) {
		t.Fatalf("Write of an unexpected line = %v, want ErrBroken", err)
	}
	msg := rec.messages()
	if !strings.Contains(msg, "test.ndjson:1") || !strings.Contains(msg, `$.message.content: want "hi", got "bye"`) {
		t.Fatalf("the failure does not name the line and the difference:\n%s", msg)
	}
	// The harness has ended for the driver: stdout breaks, Wait returns.
	if _, err := io.ReadAll(p); !errors.Is(err, ErrBroken) {
		t.Fatalf("stdout after the failure: %v", err)
	}
	if err := p.Wait(); err == nil {
		t.Fatal("Wait after the failure reports success")
	}

	// A line after the last expected one fails too.
	rec2 := &recorder{TB: t}
	p2 := start(t, NewReplay(rec2, parse(t, `< {"ready":true}`)))
	if _, err := io.WriteString(p2, "{\"late\":1}\n"); err == nil || !strings.Contains(rec2.messages(), "after the last one") {
		t.Fatalf("a line past the end: %v, %q", err, rec2.messages())
	}

	// So does closing stdin while lines are still expected.
	rec3 := &recorder{TB: t}
	p3 := start(t, NewReplay(rec3, parse(t, `> {"a":1}`, `> {"b":2}`)))
	io.WriteString(p3, "{\"a\":1}\n")
	p3.CloseWrite()
	if msg := rec3.messages(); !strings.Contains(msg, "closed stdin with 1 expected lines unwritten, the first at line 2") {
		t.Fatalf("closing early: %q", msg)
	}
}

func TestReplayWaitsForStdinToCloseAtAnEOFDirective(t *testing.T) {
	tr := parse(t,
		`> {"a":1}`,
		`# {"eof":true}`,
		`< {"bye":true}`,
	)
	r := NewReplay(t, tr)
	p := start(t, r)
	io.WriteString(p, "{\"a\":1}\n")
	got := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(p)
		got <- b
	}()
	select {
	case b := <-got:
		t.Fatalf("the harness spoke before stdin closed: %q", b)
	case <-time.After(20 * time.Millisecond):
	}
	p.CloseWrite()
	if b := <-got; string(b) != "{\"bye\":true}\n" {
		t.Fatalf("after EOF: %q", b)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestReplayKeepsThePaceOfTheTranscript(t *testing.T) {
	tr := parse(t, `# {"pace":"30ms"}`, `< {"n":1}`, `< {"n":2}`, `# {"pause":"40ms"}`, `< {"n":3}`)
	p := start(t, NewReplay(t, tr))
	begin := time.Now()
	b, err := io.ReadAll(p)
	if err != nil || string(b) != "{\"n\":1}\n{\"n\":2}\n{\"n\":3}\n" {
		t.Fatalf("stdout %q, %v", b, err)
	}
	if took := time.Since(begin); took < 130*time.Millisecond {
		t.Fatalf("three paced lines and a pause took %v, want at least 130ms", took)
	}
}

func TestKillEndsTheReplayAtOnce(t *testing.T) {
	tr := parse(t, `# {"pause":"1h"}`, `< {"never":true}`, `> {"a":1}`)
	r := NewReplay(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	pp, err := r.Start(ctx, []string{"codex"}, nil, "/")
	if err != nil {
		t.Fatal(err)
	}
	cancel() // like exec.CommandContext, the end of ctx kills
	var exit *harness.ExitError
	if err := pp.Wait(); !errors.As(err, &exit) || exit.Signal != "killed" {
		t.Fatalf("Wait = %v, want killed", err)
	}
	if b, err := io.ReadAll(pp); len(b) != 0 || err != nil {
		t.Fatalf("stdout of a killed replay: %q, %v", b, err)
	}
	if _, err := pp.Write([]byte("{}\n")); err == nil {
		t.Fatal("a killed replay takes input")
	}
}

func TestEveryP0RecordingReplaysToAClientWithIdsOfItsOwn(t *testing.T) {
	// The recorded client lines are written back as Next hands them out,
	// except that every id the client chooses gets a value of its own: a
	// string id becomes "cli-<id>", the integer id of a request 1000 more.
	// Every recording must then play to its end, and no harness line may
	// still carry a recorded id the client replaced: the matcher and the
	// substitution hold on real data.
	for _, path := range p0Recordings(t) {
		tr, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		r := NewReplay(t, tr)
		p := start(t, r)
		drained := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(p)
			drained <- string(b)
		}()
		renamed := map[string]bool{}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		for {
			l, err := p.Next(ctx)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if _, err := io.WriteString(p, ownIDs(t, p, original(tr, l), l.Text, renamed)+"\n"); err != nil {
				t.Fatalf("%s:%d: %v", path, l.N, err)
			}
		}
		cancel()
		p.CloseWrite()
		out := <-drained
		if err := p.Wait(); err != nil && tr.Code == 0 {
			t.Fatalf("%s: %v", path, err)
		}
		for id := range renamed {
			if strings.Contains(out, quote(id)) {
				t.Errorf("%s: a harness line still carries %s, which the client replaced", path, id)
			}
		}
	}
}

// ownUUIDs finds the UUIDs of the recordings inside longer strings, and
// the ones ownIDs gave a value of its own already, which it leaves alone.
var ownUUIDs = regexp.MustCompile(`(cli-)?00000000-0000-4000-8000-[0-9]{12}`)

// original returns the recorded text of a line Next handed out.
func original(tr *Transcript, l Line) string {
	for _, x := range tr.Lines {
		if x.N == l.N {
			return x.Text
		}
	}
	return ""
}

// ownIDs gives the unbound ids of a client line values of the client's
// own and records the string ones it replaced. recorded is the line as the
// transcript has it, line as Next handed it out.
func ownIDs(t *testing.T, p *Pipe, recorded, line string, renamed map[string]bool) string {
	t.Helper()
	n, err := parseNode([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := parseNode([]byte(recorded))
	if err != nil {
		t.Fatal(err)
	}
	if rpcSpace(rec, true) == "client" {
		id := n.get("id")
		if _, bound := p.Bound("client:" + rec.get("id").str); !bound {
			var v int
			fmt.Sscan(id.str, &v)
			id.str = fmt.Sprint(v + 1000)
		}
	}
	// First the whole ids, then the UUIDs of them inside longer strings,
	// as a client that builds a string from its own id would.
	mine := map[*node]bool{}
	var walk func(x *node, whole bool)
	walk = func(x *node, whole bool) {
		switch x.kind {
		case 's':
			_, bound := p.Bound(x.str)
			switch {
			case whole && isIDForm(x.str) && !bound:
				renamed[x.str] = true
				x.str = "cli-" + x.str
				mine[x] = true
			case !whole && !mine[x]:
				x.str = ownUUIDs.ReplaceAllStringFunc(x.str, func(id string) string {
					if renamed[id] {
						return "cli-" + id // not yet bound, so not yet replaced by Next
					}
					return id
				})
			}
		case 'a':
			for _, e := range x.elems {
				walk(e, whole)
			}
		case 'o':
			for _, v := range x.vals {
				walk(v, whole)
			}
		}
	}
	walk(n, true)
	walk(n, false)
	return n.json()
}

func TestABarrierHoldsTheNextClientLineBackUntilTheLinesAboveArePlayed(t *testing.T) {
	lines := []string{
		`> {"type":"user","message":{"content":"first"}}`,
		`# {"pause":"50ms"}`,
		`< {"type":"result"}`,
		`# {"barrier":true}`,
		`< {"type":"command_lifecycle","state":"completed"}`,
		`> {"type":"user","message":{"content":"queued"}}`,
		`< {"type":"result"}`,
	}
	both := `{"type":"user","message":{"content":"first"}}` + "\n" + `{"type":"user","message":{"content":"queued"}}` + "\n"

	// A driver that writes the queued message with the first one, before
	// the result, fails at the barrier.
	rec := &recorder{TB: t}
	p := start(t, NewReplay(rec, parse(t, lines...)))
	if _, err := io.WriteString(p, both); !errors.Is(err, ErrBroken) {
		t.Fatalf("writing past the barrier = %v, want ErrBroken", err)
	}
	if msg := rec.messages(); !strings.Contains(msg, "test.ndjson:4: the client wrote line 6 before the harness reached the barrier") {
		t.Fatalf("the failure does not name the barrier:\n%s", msg)
	}

	// One that writes it after reading the result passes.
	p = start(t, NewReplay(t, parse(t, lines...)))
	io.WriteString(p, `{"type":"user","message":{"content":"first"}}`+"\n")
	br := bufio.NewReader(p)
	if got := readLine(t, br); got != `{"type":"result"}` {
		t.Fatalf("first line %s", got)
	}
	if _, err := io.WriteString(p, `{"type":"user","message":{"content":"queued"}}`+"\n"); err != nil {
		t.Fatalf("writing after the result: %v", err)
	}
	p.CloseWrite()
	io.ReadAll(br)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}

	// Without the barrier, the client may write ahead, as to a real stdin.
	var free []string
	for _, l := range lines {
		if !strings.Contains(l, "barrier") {
			free = append(free, l)
		}
	}
	p = start(t, NewReplay(t, parse(t, free...)))
	if _, err := io.WriteString(p, both); err != nil {
		t.Fatalf("writing ahead without a barrier: %v", err)
	}
	p.CloseWrite()
	io.ReadAll(p)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestABrokenReplayEndsAtOnceDuringAPause(t *testing.T) {
	waitBriefly := func(t *testing.T, what string, f func() error) error {
		t.Helper()
		ch := make(chan error, 1)
		go func() { ch <- f() }()
		select {
		case err := <-ch:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still waits for the pause", what)
		}
		return nil
	}
	for _, c := range []struct {
		name    string
		breakIt func(p *Pipe)
	}{
		{"an unexpected line", func(p *Pipe) {
			if _, err := io.WriteString(p, "{\"b\":2}\n"); !errors.Is(err, ErrBroken) {
				t.Fatalf("Write = %v, want ErrBroken", err)
			}
		}},
		{"stdin closed early", func(p *Pipe) { p.CloseWrite() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &recorder{TB: t}
			p := start(t, NewReplay(rec, parse(t, `# {"pause":"1h"}`, `# stderr later`, `< {"x":1}`, `> {"a":1}`)))
			c.breakIt(p)
			var exit *harness.ExitError
			if err := waitBriefly(t, "Wait", p.Wait); !errors.As(err, &exit) || exit.Code != 1 || exit.Signal != "" {
				t.Fatalf("Wait = %v, want exit code 1, not killed", err)
			}
			if err := waitBriefly(t, "the stderr reader", func() error {
				_, err := io.ReadAll(p.Stderr())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if !rec.Failed() {
				t.Fatal("the broken replay did not fail the test")
			}
		})
	}
}

func TestClosingStdinAfterAnUnterminatedLineFails(t *testing.T) {
	rec := &recorder{TB: t}
	p := start(t, NewReplay(rec, parse(t, `> {"a":1}`, `< {"ok":1}`)))
	if _, err := io.WriteString(p, "{\"a\":1}\n{\"extra\":1}"); err != nil {
		t.Fatal(err)
	}
	p.CloseWrite()
	io.ReadAll(p)
	if err := p.Wait(); err == nil {
		t.Fatal("Wait reports success after trailing input")
	}
	if msg := rec.messages(); !strings.Contains(msg, `closed stdin after a line without a newline:`) || !strings.Contains(msg, `{"extra":1}`) {
		t.Fatalf("the failure does not name the trailing input:\n%s", msg)
	}
	if w := p.Written(); len(w) != 2 || w[1] != `{"extra":1}` {
		t.Fatalf("written %q", w)
	}
}
