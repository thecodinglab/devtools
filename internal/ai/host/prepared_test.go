package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// prepare writes a prepared conversation with a new id into o's store, as
// ai.start does, and sets o to resume it.
func prepare(t *testing.T, o *Options, p store.Prepared) string {
	t.Helper()
	p.ID, p.Cwd, p.Created = store.NewID(), o.Cwd, time.Now()
	if p.Harness == "" {
		p.Harness = harness.Codex
	}
	if err := o.Dir.WritePrepared(&p); err != nil {
		t.Fatal(err)
	}
	o.ID, o.Cwd, o.Resume = p.ID, "", true
	return p.ID
}

// noImage is Prepare's goes for one whose image is gone.
func noImage(p *store.Prepared) bool { return len(p.Images) == 0 }

func gone(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func TestAPreparedConversationStartsAsTheUsersOwnWithItsMessageAndImages(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	cwd := o.Cwd
	png := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(png, []byte("\x89PNG\r\n\x1a\nrest"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := prepare(t, &o, store.Prepared{Harness: harness.Claude, Model: "opus", Effort: "high", Prompt: "fix it\nplease", Images: []string{png}, Device: "phone1"})
	h := start(t, o)

	fake := f.claude.Started()[0]
	call := fake.Calls()[0]
	if call.Input.Text != "fix it\nplease" || len(call.Input.Images) != 1 || call.Input.Images[0].MediaType != "image/png" {
		t.Fatalf("the harness got %+v", call.Input)
	}
	opts := f.claude.Options()[0]
	if opts.Model != "opus" || opts.Effort != "high" || opts.Cwd != cwd || opts.Resume != "" || opts.StrictMCP {
		t.Fatalf("the harness started with %+v", opts)
	}
	r, err := o.Dir.ReadRecord(id)
	if err != nil || r.Origin != store.OriginTUI || r.Parent != "" || r.Title != "fix it" || r.Cwd != cwd ||
		!slices.Equal(r.Clients, []store.Client{{ID: id, Ref: "turn-1"}}) {
		t.Fatalf("the record is %+v (%v)", r, err)
	}
	if !gone(o.Dir.PreparedPath(id)) {
		t.Fatal("the prepared conversation is still there")
	}
	// The phone's own repeat of the message finds it sent.
	ref, err := dial(t, h).SendClient(context.Background(), harness.Input{Text: "fix it\nplease"}, id)
	if err != nil || ref != "turn-1" || len(sends(fake)) != 1 {
		t.Fatalf("the repeat got %q, %v; the harness %q", ref, err, sends(fake))
	}
	stop(t, h)
	h = start(t, o)
	if got := sends(f.claude.Started()[1]); len(got) != 0 {
		t.Fatalf("a later start sent %q again", got)
	}
}

func TestAPreparedConversationWithoutAMessageWaits(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	id := prepare(t, &o, store.Prepared{Title: "Later"})
	h := start(t, o)
	if s := h.Conversation().Snapshot(); s.Status != conv.Idle || s.Title != "Later" || s.Harness != harness.Codex {
		t.Fatalf("the conversation is %+v", s)
	}
	if len(f.codex.Started()[0].Calls()) != 0 || !gone(o.Dir.PreparedPath(id)) {
		t.Fatal("something was sent, or the file is still there")
	}
}

func TestAPreparedConversationWhoseHarnessDoesNotStartKeepsItsMessageForTheNextStart(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	id := prepare(t, &o, store.Prepared{Prompt: "go"})
	f.codex.StartErr = errors.New("not logged in")
	begin := time.Now()
	if h, err := Start(context.Background(), o); err == nil {
		stop(t, h)
		t.Fatal("the start succeeded")
	}
	if gone(o.Dir.PreparedPath(id)) || !gone(o.Dir.RecordPath(id)) {
		t.Fatal("the prepared conversation is gone, or its record is there")
	}
	why, err := o.Dir.ReadStartFailure(id)
	if err != nil || !strings.Contains(why.Text, "not logged in") || why.At.Before(begin.Add(-time.Second)) {
		t.Fatalf("the failure says %+v (%v)", why, err)
	}
	f.codex.StartErr = nil
	start(t, o)
	if got := sends(f.codex.Started()[0]); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("codex got %q", got)
	}
	if !gone(o.Dir.StartFailurePath(id)) {
		t.Fatal("the failure is still told after a start that succeeded")
	}
}

func TestAPreparedMessageTheHostCannotSendEndsTheStartAndIsKept(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	png := filepath.Join(t.TempDir(), "photo.png")
	id := prepare(t, &o, store.Prepared{Prompt: "go", Images: []string{png}})
	if h, err := Start(context.Background(), o); err == nil {
		stop(t, h)
		t.Fatal("the start succeeded without the image")
	}
	why, err := o.Dir.ReadStartFailure(id)
	if err != nil || !strings.Contains(why.Text, "photo.png") {
		t.Fatalf("the failure says %+v (%v)", why, err)
	}
	r, err := o.Dir.ReadRecord(id)
	if err != nil || o.Dir.Empty(r) {
		t.Fatalf("a cleanup would take the conversation: %+v (%v)", r, err)
	}
	if err := os.WriteFile(png, []byte("\x89PNG\r\n\x1a\nrest"), 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, o)
	if got := sends(f.codex.Started()[1]); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("codex got %q", got)
	}
}

func TestAMessageWhoseImageIsGoneIsReplacedAndTheNewOneGoesOnce(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	cwd := o.Cwd
	id := prepare(t, &o, store.Prepared{Prompt: "go", Title: "First", Images: []string{filepath.Join(t.TempDir(), "photo.png")}})
	if h, err := Start(context.Background(), o); err == nil {
		stop(t, h)
		t.Fatal("the start succeeded without the image")
	}
	again := &store.Prepared{ID: id, Cwd: cwd, Harness: harness.Claude, Prompt: "again", Title: "Second", Created: time.Now()}
	if err := o.Dir.Prepare(again, 0, noImage); err != nil {
		t.Fatal(err)
	}
	if !gone(o.Dir.RecordPath(id)) || !gone(o.Dir.StartFailurePath(id)) {
		t.Fatal("something of the start that failed is still there")
	}
	h := start(t, o)
	if err := o.Dir.Prepare(again, 0, noImage); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("prepared under a host that runs: %v", err)
	}
	if got := sends(f.claude.Started()[0]); !slices.Equal(got, []string{"again"}) || h.Conversation().Snapshot().Title != "Second" {
		t.Fatalf("claude got %q in %q", got, h.Conversation().Snapshot().Title)
	}
	stop(t, h)
	if err := o.Dir.Prepare(again, 0, noImage); !errors.Is(err, store.ErrSent) || !gone(o.Dir.PreparedPath(id)) {
		t.Fatalf("prepared again after it was sent: %v", err)
	}
}

func TestAPreparedConversationOlderThanADayDoesNotStart(t *testing.T) {
	o := options(t, newFakes())
	id := prepare(t, &o, store.Prepared{Prompt: "go"})
	p, err := o.Dir.ReadPrepared(id)
	if err != nil {
		t.Fatal(err)
	}
	p.Created = time.Now().Add(-store.PreparedLife - time.Minute)
	if err := o.Dir.WritePrepared(p); err != nil {
		t.Fatal(err)
	}
	if h, err := Start(context.Background(), o); !errors.Is(err, ErrNoRecord) {
		if err == nil {
			stop(t, h)
		}
		t.Fatalf("the start: %v", err)
	}
}

func TestAPreparedMessageGoesAtMostOnceWhereverItsHostIsKilled(t *testing.T) {
	for _, c := range []struct {
		step   string
		before int
		after  int
		kept   bool // the file, after the second start: the message may have been sent
	}{
		{stepAdmitted, 0, 1, false},
		{stepPending, 0, 1, false},
		{stepPended, 0, 0, true},
		{"inside", 1, 1, true},
		{stepReturned, 1, 1, true},
		{stepSettled, 1, 1, false},
	} {
		t.Run(c.step, func(t *testing.T) {
			t.Parallel()
			d := shortDir(t)
			id := store.NewID()
			if err := d.WritePrepared(&store.Prepared{ID: id, Cwd: t.TempDir(), Harness: harness.Claude, Prompt: "once", Created: time.Now()}); err != nil {
				t.Fatal(err)
			}
			r := clientRun{State: d.Root(), ID: id, Resume: true, Prepared: true, Step: c.step, Sent: filepath.Join(t.TempDir(), "sent")}
			r.runKilled(t)
			if n := r.sent(t); n != c.before || gone(d.PreparedPath(id)) {
				t.Fatalf("the harness got the message %d times before the second start, want %d; the file is gone: %v", n, c.before, gone(d.PreparedPath(id)))
			}
			r.Step = ""
			for range 2 {
				if out, err := r.run(t); err != nil || out != "started" {
					t.Fatalf("the next start: %q, %v", out, err)
				}
				if n := r.sent(t); n != c.after {
					t.Fatalf("the harness got the message %d times, want %d", n, c.after)
				}
			}
			if kept := !gone(d.PreparedPath(id)); kept != c.kept {
				t.Fatalf("the file is kept: %v, want %v", kept, c.kept)
			}
			// The phone that prepared it is told, though the host runs.
			first, uncertain, err := d.First(id)
			if err != nil || uncertain != c.kept || !first.Is("once", nil) || first.Is("another", nil) {
				t.Fatalf("the first message is %+v, uncertain %v, want %v (%v)", first, uncertain, c.kept, err)
			}
		})
	}
}
