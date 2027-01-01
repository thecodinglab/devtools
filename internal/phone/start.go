package phone

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
	"devtools/internal/session"
)

// aiStart starts a conversation in a pane of the server, or finds the one
// there is. Each step looks first at what the one before may have left, so
// a repeat at any time goes on where the first one stopped and starts
// nothing twice: a host, a record, a prepared file, a pane reserved for
// the id.
func (o *Options) aiStart(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.AIStart
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	if !store.Valid(q.Conversation) {
		return nil, nil, invalid("not the id of a conversation")
	}
	d, err := o.state()
	if err != nil {
		return nil, nil, err
	}
	if _, ok := d.LiveRun(q.Conversation); ok {
		if _, err := spawn.WaitReady(ctx, d, q.Conversation, 5*time.Second); err == nil {
			return phonewire.AIStartReply{Pane: o.paneOf(ctx, q.Conversation), Started: true, First: first(d, q)}, nil, nil
		}
	}

	open, prepared, err := o.opening(c, d, q)
	if err != nil {
		return nil, nil, err
	}
	s, err := dialServer(ctx, o.Version)
	if err != nil {
		return nil, nil, noServer(err)
	}
	defer s.Close()
	if !s.has(proto.CapAIOpen) {
		return nil, nil, &CallError{phonewire.CodeNoServer, "the devtools server of the machine is too old to start a conversation: run devtools server restart there"}
	}
	if prepared != nil {
		d.PrunePrepared(time.Now())
		err := d.Prepare(prepared, store.ResumeWait, func(p *store.Prepared) bool { return sendable(d, p) })
		if errors.Is(err, store.ErrBusy) || errors.Is(err, store.ErrSent) || errors.Is(err, store.ErrPrepared) {
			// Another ai.start or a host came first: this goes on with what it
			// finds now, as a repeat, and says whose message it is (first).
			prepared = nil
			open, _, err = o.opening(c, d, q)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	var at proto.AIOpenResult
	if err := s.ask(open, &at); err != nil {
		// Without an answer the pane may be there and about to read the
		// file; with one nothing was opened.
		var ce *CallError
		if errors.As(err, &ce) {
			if prepared != nil {
				d.Unprepare(prepared)
			}
			switch ce.Code {
			case proto.CodeNoDir, proto.CodeLimit, proto.CodeInvalid:
			case proto.CodeUnsupported:
				ce.Code = phonewire.CodeNoServer
			default:
				ce.Code = proto.CodeInternal
			}
		}
		return nil, nil, err
	}
	r := o.waitStarted(ctx, s, d, open, at)
	r.First = first(d, q)
	if !r.Started && r.Why != phonewire.WhyTimeout {
		rec, err := d.ReadRecord(q.Conversation)
		r.Unsent = errors.Is(err, os.ErrNotExist) || err == nil && d.Unsent(rec)
	}
	return r, nil, nil
}

// first is AIStartReply.First for the request q: what the record, or before
// there is one the prepared conversation, says of the message it brought.
func first(d store.Dir, q phonewire.AIStart) string {
	f, uncertain, err := d.First(q.Conversation)
	switch {
	case err != nil:
		return phonewire.FirstUncertain
	case (q.Prompt != "" || len(q.Images) > 0) && !f.Is(validPrompt(q), q.Images):
		return phonewire.FirstOther
	case uncertain:
		return phonewire.FirstUncertain
	}
	return ""
}

func validPrompt(q phonewire.AIStart) string { return strings.ToValidUTF8(q.Prompt, "\uFFFD") }

// sendable reports whether the images of p are still there.
func sendable(d store.Dir, p *store.Prepared) bool {
	return !slices.ContainsFunc(p.Images, func(path string) bool { return !keptImage(d, path) })
}

func noServer(err error) error {
	if errors.Is(err, errNoServer) {
		return &CallError{phonewire.CodeNoServer, "no devtools server runs on the machine"}
	}
	return &CallError{phonewire.CodeNoServer, "the devtools server of the machine does not answer: " + oneLine(err.Error(), 300)}
}

// opening is what the server is asked for, and the prepared conversation
// to write before that, nil when there is something to go on with.
func (o *Options) opening(c Caller, d store.Dir, q phonewire.AIStart) (proto.AIOpen, *store.Prepared, error) {
	open := proto.AIOpen{Conversation: q.Conversation}
	rec, err := d.ReadRecord(q.Conversation)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return open, nil, err
	}
	p, perr := d.ReadPrepared(q.Conversation)
	// What was prepared can be sent while its images are there. One that
	// cannot takes a whole request in its place, also when a host left a
	// record of the attempt (store.Dir.Prepare, which looks again).
	goes := perr == nil && sendable(d, p)
	whole := q.Harness != "" && (perr == nil || errors.Is(perr, os.ErrNotExist) && (q.Prompt != "" || len(q.Images) > 0))
	if err == nil && (goes || !whole || !d.Unsent(rec)) {
		if fi, err := os.Stat(rec.Cwd); err != nil || !fi.IsDir() {
			return open, nil, &CallError{proto.CodeNoDir, "the directory of the conversation is gone: " + oneLine(rec.Cwd, 1<<10)}
		}
		open.Cwd, open.Name = rec.Cwd, o.sessionName(rec.Cwd, rec.Project, rec.Worktree)
		return open, nil, nil
	}
	if perr != nil && !errors.Is(perr, os.ErrNotExist) {
		return open, nil, perr
	}
	if perr == nil && (goes || q.Harness == "") {
		open.Cwd, open.Name = p.Cwd, o.sessionName(p.Cwd, "", "")
		return open, nil, nil
	}

	if q.Cwd == "" && q.Harness == "" {
		return open, nil, errNoConversation()
	}
	at, err := o.worktree(q.Cwd, true)
	if err != nil {
		return open, nil, err
	}
	switch {
	case !q.Harness.Valid():
		return open, nil, invalid("the harness is claude or codex")
	case len(q.Prompt) > phonewire.MaxPrompt:
		return open, nil, invalid("the message is too long")
	case len(q.Title) > phonewire.MaxTitle || oneLine(q.Title, phonewire.MaxTitle) != q.Title:
		return open, nil, invalid("the title is one line of at most 256 bytes")
	case !word(q.Model) || !word(q.Effort):
		return open, nil, invalid("the model or the effort is none")
	case len(q.Images) > harness.MaxImages:
		return open, nil, invalid("too many images")
	}
	for _, path := range q.Images {
		if !keptImage(d, path) {
			return open, nil, invalid("an image is not on the machine any more: attach it again")
		}
	}
	prepared := &store.Prepared{
		ID: q.Conversation, Cwd: at.dir, Harness: q.Harness, Model: q.Model, Effort: q.Effort,
		Prompt: validPrompt(q), Images: q.Images, Title: q.Title, Created: time.Now(), Device: c.Device.ID,
	}
	if err := prepared.Check(); err != nil {
		return open, nil, invalid(err.Error())
	}
	open.Cwd, open.Name = prepared.Cwd, session.Name(at.Project, at.Worktree)
	return open, prepared, nil
}

// word reports whether s can be the name of a model or an effort: at most
// MaxModel bytes without a blank, and not what a command line reads as an
// option.
func word(s string) bool {
	return len(s) <= phonewire.MaxModel && !strings.HasPrefix(s, "-") && !strings.ContainsFunc(s, func(r rune) bool { return r <= 0x20 || r == 0x7f })
}

// keptImage reports whether path is an image image.put kept: a regular
// file, no symlink, <images>/<directory>/<name>.
func keptImage(d store.Dir, path string) bool {
	if filepath.Clean(path) != path || len(path) > harness.MaxImagePath || filepath.Dir(filepath.Dir(path)) != d.Images() {
		return false
	}
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

// sessionName is the label of a session opened for a conversation in cwd,
// "" when it lies in no worktree of a root.
func (o *Options) sessionName(cwd, project, worktree string) string {
	if project == "" {
		at, err := o.worktree(cwd, true)
		if err != nil {
			return ""
		}
		project, worktree = at.Project, at.Worktree
	}
	return session.Name(project, worktree)
}

// paneWait bounds how long a repeat waits for the server to name the pane of
// a conversation that has just started: the server looks for conversations
// in its panes every 5 s at the latest.
const paneWait = 6 * time.Second

// paneOf is the pane that shows the conversation, "" when it runs outside
// every pane, or the server says nothing of it within paneWait.
func (o *Options) paneOf(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, paneWait)
	defer cancel()
	s, err := dialServer(ctx, o.Version)
	if err != nil {
		return ""
	}
	defer s.Close()
	look := time.NewTicker(paneWait / 60)
	defer look.Stop()
	for {
		snap, err := s.snapshot()
		if err != nil {
			return ""
		}
		for _, a := range snap.Agents {
			if a.Conversation == id {
				return a.Pane
			}
		}
		// A server that cannot open conversations does not name theirs.
		if !s.has(proto.CapAIOpen) || slices.ContainsFunc(snap.Hosts, func(h proto.AIHost) bool { return h.Conversation == id }) {
			return ""
		}
		select {
		case <-look.C:
		case <-ctx.Done():
			return ""
		}
	}
}

// startLook is how often the pane is looked at while its host is waited
// for.
const startLook = time.Second

// waitStarted waits for the hello of the host in the pane at, and says why
// none came.
//
// A server that started nothing found a pane that runs the conversation, by
// what it knew when it last looked. When that pane shows a shell, the
// conversation has ended since, and the server is asked again until it has
// seen that too and starts it. Asking again starts nothing twice.
func (o *Options) waitStarted(ctx context.Context, s *server, d store.Dir, open proto.AIOpen, at proto.AIOpenResult) phonewire.AIStartReply {
	id := open.Conversation
	r := phonewire.AIStartReply{Pane: at.Pane}
	bound := o.startIn
	if bound == 0 {
		bound = phonewire.StartWaitSeconds * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	ready := make(chan bool, 1)
	go func() {
		_, err := spawn.WaitReady(ctx, d, id, bound)
		ready <- err == nil
	}()
	look := time.NewTicker(min(startLook, bound/4))
	defer look.Stop()
	shell := false // the pane shows a shell that runs nothing
	begun := time.Now().Add(-2 * time.Second)
	for {
		select {
		case ok := <-ready:
			switch {
			case ok:
				r.Started = true
			case shell:
				r.Why, r.Text = whyShell()
			default:
				r.Why, r.Text = phonewire.WhyTimeout, "the conversation did not answer within "+bound.Round(time.Second).String()
			}
			return r
		case <-look.C:
		}
		// The host says itself why its harness did not start.
		if f, err := d.ReadStartFailure(id); err == nil && f.At.After(begun) {
			r.Why, r.Text = phonewire.WhyFailed, oneLine(f.Text, 1<<10)
			return r
		}
		snap, err := s.snapshot()
		if err != nil {
			continue // the server restarts, say; the host is what counts
		}
		i := slices.IndexFunc(snap.Panes, func(p proto.Pane) bool { return p.ID == at.Pane })
		if i < 0 || snap.Panes[i].State == proto.PaneExited {
			cancel()
			if <-ready { // it said hello in between
				r.Started = true
				return r
			}
			r.Why, r.Text = whyShell()
			return r
		}
		p := snap.Panes[i]
		shell = p.State == proto.PaneRunning && !p.Busy && isShell(p.Program)
		if shell && !at.Started {
			var next proto.AIOpenResult
			if err := s.ask(open, &next); err == nil {
				at, r.Pane = next, next.Pane
				shell = !at.Started
			}
		}
	}
}

// whyShell is what is said of a pane that shows no conversation.
func whyShell() (why, text string) {
	return phonewire.WhyShell, "devtools ai ended before the conversation began; the terminal of the pane shows why"
}

func isShell(program string) bool {
	switch strings.TrimPrefix(filepath.Base(program), "-") {
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "nu":
		return true
	}
	return false
}
