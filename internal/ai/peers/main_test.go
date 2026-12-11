package peers

import (
	"context"
	"sync"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/remote"
)

// The tests dial no machine: a fakeDialer hands out fakeLinks, each of a
// machine played as its peer says. Every link a test is given is recorded,
// so that the test can check it was closed.

// peer is how one machine of a fakeDialer behaves.
type peer struct {
	// fail, when set, is the dial's failure; noLogin fails the dial as
	// remote.NeedsLogin when it may not log in.
	fail    *remote.Failure
	noLogin bool
	// dialDelay holds the dial back; a dial that sees its context end
	// first fails as unreachable, as the real one does, unless
	// ignoreCtx, when it returns its link after the delay anyway.
	dialDelay time.Duration
	ignoreCtx bool
	// stopDelay is how long a dial whose context ended takes to stop, as
	// the real one takes to kill and reap its ssh; stopped, when set, is
	// sent the time it stopped at.
	stopDelay time.Duration
	stopped   chan<- time.Time
	// caps are the welcome's capabilities.
	caps []string
	// answer, when set, is what the machine sends for a request; nil
	// sends nothing, and the link stays open until it is closed.
	answer func(req proto.Msg) []proto.Msg
	// end, when set, ends the link with this failure once a request
	// comes, without an answer.
	end *remote.Failure
}

// dial is one call of Dial.
type dial struct {
	machine string
	login   bool
}

type fakeDialer struct {
	t     *testing.T
	peers map[string]peer

	mu    sync.Mutex
	dials []dial
	links []*fakeLink
}

func newDialer(t *testing.T, peers map[string]peer) *fakeDialer {
	return &fakeDialer{t: t, peers: peers}
}

func (d *fakeDialer) Dial(ctx context.Context, machine string, login bool) (remote.Link, *remote.Failure) {
	d.mu.Lock()
	d.dials = append(d.dials, dial{machine, login})
	d.mu.Unlock()
	p, ok := d.peers[machine]
	if !ok {
		d.t.Errorf("a dial to %q, which the test does not know", machine)
		return nil, &remote.Failure{Reason: remote.Unreachable, Text: "unknown"}
	}
	if p.dialDelay > 0 {
		delay := time.After(p.dialDelay)
		select {
		case <-delay:
		case <-ctx.Done():
			if !p.ignoreCtx {
				time.Sleep(p.stopDelay)
				if p.stopped != nil {
					p.stopped <- time.Now()
				}
				return nil, &remote.Failure{Reason: remote.Unreachable, Text: "the attempt was cancelled"}
			}
			<-delay
		}
	}
	if p.noLogin && !login {
		return nil, &remote.Failure{Reason: remote.NeedsLogin, Text: "no ssh connection to " + machine + " is open"}
	}
	if p.fail != nil {
		return nil, p.fail
	}
	l := &fakeLink{
		p:       p,
		welcome: proto.Welcome{Gen: proto.Gen, Caps: p.caps, Host: "self-named-" + machine},
		recv:    make(chan proto.Msg, 16),
		closed:  make(chan struct{}),
	}
	d.mu.Lock()
	d.links = append(d.links, l)
	d.mu.Unlock()
	return l, nil
}

// dialed returns the dials so far.
func (d *fakeDialer) dialed() []dial {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]dial(nil), d.dials...)
}

// linkCount returns how many links were handed out so far.
func (d *fakeDialer) linkCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.links)
}

// waitLinks waits up to two seconds for the dials to have handed out n
// links, and returns how many they handed out: a dial that returns after
// its cut hands its link out late.
func (d *fakeDialer) waitLinks(n int) int {
	deadline := time.Now().Add(2 * time.Second)
	for d.linkCount() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return d.linkCount()
}

// allClosed fails the test unless every link handed out is closed within
// a second: a link of a dial that returned after its cut is closed when
// the dial returns, after Search.
func (d *fakeDialer) allClosed(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	links := append([]*fakeLink(nil), d.links...)
	d.mu.Unlock()
	for _, l := range links {
		select {
		case <-l.closed:
		case <-time.After(time.Second):
			t.Errorf("the link of a machine (welcome %+v) was never closed", l.welcome)
		}
	}
}

type fakeLink struct {
	p       peer
	welcome proto.Welcome
	recv    chan proto.Msg

	mu        sync.Mutex
	sent      []proto.Msg
	err       *remote.Failure
	closeOnce sync.Once
	closed    chan struct{}
	ended     bool
}

func (l *fakeLink) Send(m proto.Msg) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return context.Canceled
	}
	l.sent = append(l.sent, m)
	switch {
	case l.p.end != nil:
		l.err, l.ended = l.p.end, true
		close(l.recv)
	case l.p.answer != nil:
		for _, a := range l.p.answer(m) {
			l.recv <- a
		}
	}
	return nil
}

func (l *fakeLink) Recv() <-chan proto.Msg { return l.recv }
func (l *fakeLink) Welcome() proto.Welcome { return l.welcome }

func (l *fakeLink) Err() *remote.Failure {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *fakeLink) Close() {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		if !l.ended {
			l.ended = true
			close(l.recv)
		}
		l.mu.Unlock()
		close(l.closed)
	})
}

// requests returns what was sent over the link.
func (l *fakeLink) requests() []proto.Msg {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]proto.Msg(nil), l.sent...)
}
