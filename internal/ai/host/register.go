package host

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
)

// The registration of a host outside a devtools pane with the devtools
// server of its machine (section 2 of docs/ai-plan.md, "What works where",
// row "Status in the hub"; proto/aihost.go). Inside a pane the pane's
// tracker reports the conversation as an agent of the pane; outside one no
// tracker sees it, so the host tells the server itself how it stands, and
// the hub and devtools agents list it with the agents of the panes.
//
// Options.Register names the server's socket; "" registers nothing, and
// a host in a pane never registers (the CLI sets it to proto.SocketPath()
// outside a pane unless DEVTOOLS_AI_REGISTER is 0). The registration runs
// on a goroutine of its own, as the keep-awake lock does (awake.go), since
// it dials and writes and the owner goroutine, which reports the status,
// must never block. The owner hands it the newest report (set); reports
// that come faster than they can be written are coalesced to the newest
// one, which is the only one that matters.
//
// One connection at a time, a one-shot connection of this machine:
//
//  1. dial the socket and check that the process at its other end is of
//     this user (PeerUID == getuid(), as the host's endpoint checks its
//     peers): the report names the conversation's id, directory, pid and
//     the title its first message gave, which go to no other user. A
//     devtools server refuses to start with a state directory that is not
//     the user's alone, but the socket may be named by DEVTOOLS_SOCKET or
//     XDG_STATE_HOME, and a process of another user may sit where no
//     server runs. Nothing is written to a peer of another uid; it is
//     logged once and never dialled again. A peer whose uid cannot be read
//     is logged once and dialled again after the delays of step 4, since
//     the failure may pass. Then say hello claiming ai-hosts with no pane,
//     and read the welcome within registerHello (the server's own hello
//     timeout). A server whose welcome lacks ai-hosts is older than the
//     registration: the connection is closed and the host never dials
//     again, quietly, so that an older server is not asked over and over
//     what it cannot answer. A refusal, or an err to ai.host other than
//     CodeLimit, is logged once and ends the registration too: asking
//     again would be refused again;
//  2. send ai.host at once and again each time the report changes, and a
//     ping at least every registerPing, half the server's ping interval
//     (5 s by default), since the server closes a connection that is
//     silent for two ping intervals;
//  3. read what the server sends, each message at most maxRegisterReply
//     bytes, and take a connection on which nothing arrives within
//     registerSilence (four of our pings, each answered by a pong) as
//     ended: a server that hangs is taken as gone;
//  4. when the connection ends while the host runs (the server stopped,
//     restarted or upgraded itself live, which closes every connection),
//     dial again after registerRetryMin, then after twice as long each
//     time it fails again, up to registerRetryMax. A failed dial, which is
//     what a machine without a server gives, is never logged. A
//     connection on which the server took a report starts the delays
//     over.
//
// Stop closes the connection (close), and the server deletes the record
// when the connection ends, so the conversation leaves the hub with its
// host. A host that goes headless keeps its registration: it goes on
// running, only its terminal has gone.

// EnvRegister names the variable whose value 0 keeps a host outside a
// pane from registering with the server.
const EnvRegister = "DEVTOOLS_AI_REGISTER"

// The timings of the registration. Variables, so that tests can shorten
// them; newRegister reads them once.
var (
	registerRetryMin = time.Second
	registerRetryMax = 30 * time.Second
	registerPing     = 2500 * time.Millisecond
	registerHello    = 4 * time.Second
)

// registerSilence is how long a registered connection may bring nothing
// before it is taken as ended, as a multiple of the ping: the server
// answers each ping with a pong.
const registerSilence = 4

// registerWrite bounds one write to the server: a server that reads
// nothing does not hold the goroutine longer.
const registerWrite = 5 * time.Second

// maxRegisterReply bounds a message read from the server, in bytes. What
// a one-shot connection is sent (the welcome, ok and err replies, pings
// and pongs) is far below it; a longer message ends the connection.
const maxRegisterReply = 64 << 10

// registerVersion is the version the hello names; the server only logs
// it.
const registerVersion = "devtools ai"

// The ends of one connection of the registration.
type regEnd int

const (
	regDown   regEnd = iota // ended, or never came up: dial again after the delay
	regUp                   // ended after the server took a report: dial again after the shortest delay
	regGiveUp               // this server will not take the registration: never dial again
	regQuit                 // close was called
)

// register keeps the host registered while it runs. Its methods may be
// called on a nil *register, which registers nothing: a host in a pane,
// or without a socket to register with.
type register struct {
	path string
	logf func(format string, args ...any)
	// ownUID and peerUID check the process at the other end of a
	// connection (Options.OwnUID and PeerUID): it must be of this user.
	ownUID  func() uint32
	peerUID func(*net.UnixConn) (uint32, error)

	kick chan struct{} // a buffer of one: the connection looks at the newest report again
	done chan struct{} // closed when the goroutine has ended and its connection is closed

	ctx    context.Context // ends at close
	cancel context.CancelFunc

	retryMin, retryMax, ping, hello time.Duration // as newRegister found them

	mu  sync.Mutex
	rep proto.AIHostReport // the newest report
	has bool               // rep holds one

	logged bool // owned by the goroutine: a failure has been logged
}

// newRegister starts the registration with the server at path; it sends
// nothing until the first set. nil ownUID and peerUID are getuid and
// platform.PeerUID.
func newRegister(path string, logf func(string, ...any), ownUID func() uint32, peerUID func(*net.UnixConn) (uint32, error)) *register {
	if ownUID == nil {
		ownUID = func() uint32 { return uint32(os.Getuid()) }
	}
	if peerUID == nil {
		peerUID = platform.PeerUID
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &register{
		path: path, logf: logf, ownUID: ownUID, peerUID: peerUID,
		kick: make(chan struct{}, 1), done: make(chan struct{}),
		ctx: ctx, cancel: cancel,
		retryMin: registerRetryMin, retryMax: registerRetryMax, ping: registerPing, hello: registerHello,
	}
	go r.run()
	return r
}

// set makes rep the report to send; it never blocks.
func (r *register) set(rep proto.AIHostReport) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.rep, r.has = rep, true
	r.mu.Unlock()
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// newest is the report to send, false before the first set.
func (r *register) newest() (proto.AIHostReport, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rep, r.has
}

// close ends the registration, closing its connection, and returns once
// the goroutine has ended: within one write's bound at worst. Idempotent.
func (r *register) close() {
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
}

// logOnce logs the first failure worth a line, and no later one.
func (r *register) logOnce(format string, args ...any) {
	if !r.logged && r.logf != nil {
		r.logf(format, args...)
		r.logged = true
	}
}

// run holds one connection after another, with the delays of the comment
// at the top of the file between them, until close or a server that will
// not take the registration.
func (r *register) run() {
	defer close(r.done)
	wait := r.retryMin
	for {
		switch r.connection() {
		case regQuit, regGiveUp:
			return
		case regUp:
			wait = r.retryMin
		}
		t := time.NewTimer(wait)
		select {
		case <-r.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		wait = min(2*wait, r.retryMax)
	}
}

// connection dials the server, registers and keeps the record up to date
// until the connection ends, and says how it ended. The connection and its
// reader have ended when it returns.
func (r *register) connection() regEnd {
	d := net.Dialer{Timeout: r.hello}
	nc, err := d.DialContext(r.ctx, "unix", r.path)
	if err != nil {
		if r.ctx.Err() != nil {
			return regQuit
		}
		return regDown // no server here, or not yet: never logged
	}
	defer nc.Close()
	// close ends a read or a write in progress at once.
	defer context.AfterFunc(r.ctx, func() { nc.Close() })()

	uc, _ := nc.(*net.UnixConn)
	switch uid, err := r.peerUID(uc); {
	case err != nil:
		r.logOnce("the devtools server at %s: its user could not be checked: %v; the conversation is not registered with it yet", r.path, err)
		return regDown
	case uid != r.ownUID():
		r.logOnce("the devtools server at %s belongs to another user (uid %d); the conversation is not registered with it", r.path, uid)
		return regGiveUp
	}

	end, ok := r.greet(nc)
	if !ok {
		return end
	}

	// The reader: every message is read, so that the server's writes never
	// stall; an ok says the server took a report, an err to a report ends
	// the connection with it.
	var up bool
	var failed *proto.Reply
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			nc.SetReadDeadline(time.Now().Add(registerSilence * r.ping))
			m, err := readSmall(nc)
			if err != nil {
				return
			}
			if rp, ok := proto.AsReply(m); ok && m.ID != 0 {
				if !rp.OK {
					failed = &rp
					return
				}
				up = true
			}
		}
	}()
	defer func() {
		nc.Close()
		<-ended
	}()

	write := func(m proto.Msg) bool {
		nc.SetWriteDeadline(time.Now().Add(registerWrite))
		return proto.WriteMsg(nc, m) == nil
	}
	ping := time.NewTicker(r.ping)
	defer ping.Stop()
	var sent proto.AIHostReport
	var id uint64
	looked := false // sent holds the report looked at last
	for {
		if rep, ok := r.newest(); ok && (!looked || rep != sent) {
			sent, looked = rep, true
			if err := rep.Check(); err != nil {
				// The server would refuse it: nothing is sent until the
				// next report, which may well be good.
				r.logOnce("the report of %s to the devtools server: %v", rep.ID, err)
			} else {
				id++
				if !write(proto.Request(id, rep)) {
					break
				}
			}
		}
		select {
		case <-r.ctx.Done():
			return regQuit
		case <-ended:
		case <-r.kick:
			continue
		case <-ping.C:
			if write(proto.Encode(proto.Ping{})) {
				continue
			}
		}
		break
	}
	nc.Close()
	<-ended
	switch {
	case r.ctx.Err() != nil:
		return regQuit
	case failed != nil && failed.Code == proto.CodeLimit:
		// The server keeps as many hosts as it may: one may end, so
		// asking again later can succeed.
		return regDown
	case failed != nil:
		r.logOnce("the devtools server refused the registration of the conversation: %s: %s", failed.Code, failed.Text)
		return regGiveUp
	case up:
		return regUp
	}
	return regDown
}

// greet says hello on nc as a one-shot with no pane claiming ai-hosts and
// reads the welcome within the hello's bound; false with the end of the
// connection when it did not come or lacks ai-hosts. Pings before the
// welcome are skipped: nothing else comes before it.
func (r *register) greet(nc net.Conn) (regEnd, bool) {
	nc.SetDeadline(time.Now().Add(r.hello))
	hello := proto.Hello{Gen: proto.Gen, Version: registerVersion, Caps: []string{proto.CapAIHosts}, Kind: proto.KindOneshot}
	if err := proto.WriteMsg(nc, proto.Encode(hello)); err != nil {
		return r.down(), false
	}
	for {
		m, err := readSmall(nc)
		if err != nil {
			return r.down(), false
		}
		switch m.T {
		case proto.TypeWelcome:
			var w proto.Welcome
			if m.Decode(&w) != nil {
				return r.down(), false
			}
			if !slices.Contains(w.Caps, proto.CapAIHosts) {
				return regGiveUp, false // an older server: left alone, quietly
			}
			nc.SetDeadline(time.Time{})
			return regUp, true
		case proto.TypeRefuse:
			var rf proto.Refuse
			m.Decode(&rf)
			r.logOnce("the devtools server refused the registration of the conversation: %s: %s", rf.Code, rf.Text)
			return regGiveUp, false
		}
	}
}

// down is regQuit after close, else regDown.
func (r *register) down() regEnd {
	if r.ctx.Err() != nil {
		return regQuit
	}
	return regDown
}

// readSmall is proto.ReadMsg of a message of at most maxRegisterReply
// bytes: a longer one is refused by its length prefix, before anything of
// its body is read.
func readSmall(rd io.Reader) (proto.Msg, error) {
	var prefix [4]byte
	if _, err := io.ReadFull(rd, prefix[:]); err != nil {
		return proto.Msg{}, err
	}
	n := binary.BigEndian.Uint32(prefix[:])
	if n > maxRegisterReply {
		return proto.Msg{}, proto.ErrTooLarge
	}
	return proto.ReadMsg(io.MultiReader(bytes.NewReader(prefix[:]), io.LimitReader(rd, int64(n))))
}
