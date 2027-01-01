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
// The same connection carries the notices (ai.notice, notice.go) when
// Options.Notices names a socket and the server claims ai-notices; a server
// without it takes the reports alone. A host that does not register, one in
// a pane, dials only while a notice waits for an answer, and closes the
// connection once none does. A server that then lacks ai-notices is asked
// again after registerOlder, since it may upgrade itself live. An err to a
// notice drops that notice and is logged once; it never ends the
// registration, nor does the refusal of a registration end the notices.
//
// Stop closes the connection (close), and the server deletes the record
// when the connection ends, so the conversation leaves the hub with its
// host. A host that goes headless keeps its registration: it goes on
// running, only its terminal has gone.

// EnvRegister names the variable whose value 0 keeps a host from talking to
// the server of itself: it neither registers nor sends notices.
const EnvRegister = "DEVTOOLS_AI_REGISTER"

// The timings of the registration. Variables, so that tests can shorten
// them; newRegister reads them once.
var (
	registerRetryMin = time.Second
	registerRetryMax = 30 * time.Second
	registerPing     = 2500 * time.Millisecond
	registerHello    = 4 * time.Second
	registerOlder    = 10 * time.Minute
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
	regIdle                 // ended with nothing left to tell: dial again when there is
	regOlder                // this server takes no notices: dial again after registerOlder
	regQuit                 // close was called
)

// register keeps the host registered while it runs, and tells the server
// its notices. Its methods may be called on a nil *register, which does
// neither: a host without a socket to talk to.
type register struct {
	path  string
	hosts bool     // it registers: ai.host
	notes *notices // what it tells: ai.notice; nil for nothing
	logf  func(format string, args ...any)
	// ownUID and peerUID check the process at the other end of a
	// connection (Options.OwnUID and PeerUID): it must be of this user.
	ownUID  func() uint32
	peerUID func(*net.UnixConn) (uint32, error)

	kick chan struct{} // a buffer of one: the connection looks at the newest report again
	done chan struct{} // closed when the goroutine has ended and its connection is closed

	ctx    context.Context // ends at close
	cancel context.CancelFunc
	flush  chan struct{} // closed by close: end once no notice waits, or at the first failure

	retryMin, retryMax, ping, hello, older time.Duration // as newRegister found them

	mu  sync.Mutex
	rep proto.AIHostReport // the newest report
	has bool               // rep holds one

	logged  bool // owned by the goroutine: a failure has been logged
	refused bool // owned by the goroutine: the server refused a report, and hears the notices alone
}

// newRegister starts the registration with the server at path; it sends
// nothing until the first set. hosts says whether it registers, notes
// whether it tells notices. nil ownUID and peerUID are getuid and
// platform.PeerUID.
func newRegister(path string, hosts, notes bool, logf func(string, ...any), ownUID func() uint32, peerUID func(*net.UnixConn) (uint32, error)) *register {
	if ownUID == nil {
		ownUID = func() uint32 { return uint32(os.Getuid()) }
	}
	if peerUID == nil {
		peerUID = platform.PeerUID
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &register{
		path: path, hosts: hosts, logf: logf, ownUID: ownUID, peerUID: peerUID,
		kick: make(chan struct{}, 1), done: make(chan struct{}),
		ctx: ctx, cancel: cancel, flush: make(chan struct{}),
		retryMin: registerRetryMin, retryMax: registerRetryMax, ping: registerPing, hello: registerHello, older: registerOlder,
	}
	if notes {
		r.notes = &notices{kick: r.wake}
	}
	go r.run()
	return r
}

// set makes rep the report to send; it never blocks.
func (r *register) set(rep proto.AIHostReport) {
	if r == nil || !r.hosts {
		return
	}
	r.mu.Lock()
	r.rep, r.has = rep, true
	r.mu.Unlock()
	r.wake()
}

// wake makes the goroutine look at the report and the notices again.
func (r *register) wake() {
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
// the goroutine has ended: within one write's bound at worst, after at most
// noticeFlush in which the notices that wait may still go. The stop
// sequence calls it once.
func (r *register) close() {
	if r == nil {
		return
	}
	if r.notes.waiting() {
		close(r.flush)
		select {
		case <-r.done:
		case <-time.After(noticeFlush):
		}
	}
	r.cancel()
	<-r.done
}

// registers reports whether the goroutine keeps a connection for ai.host.
func (r *register) registers() bool { return r.hosts && !r.refused }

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
		if !r.registers() && !r.notes.waiting() {
			select {
			case <-r.kick:
				continue
			case <-r.flush:
				return
			case <-r.ctx.Done():
				return
			}
		}
		pause := wait
		switch r.connection() {
		case regQuit, regGiveUp:
			return
		case regIdle:
			wait = r.retryMin
			continue
		case regOlder:
			pause = r.older
		case regUp:
			wait = r.retryMin
			pause = wait
		}
		t := time.NewTimer(pause)
		select {
		case <-r.ctx.Done():
			t.Stop()
			return
		case <-r.flush:
			t.Stop()
			return // no server answers: what waits is not told
		case <-t.C:
		}
		wait = min(2*wait, r.retryMax)
	}
}

// connection dials the server, registers and keeps the record up to date
// until the connection ends, and says how it ended. The connection and its
// reader have ended when it returns.
func (r *register) connection() regEnd {
	r.notes.begin()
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
		r.logOnce("the devtools server at %s: its user could not be checked: %v; the conversation is not told to it yet", r.path, err)
		return regDown
	case uid != r.ownUID():
		r.logOnce("the devtools server at %s belongs to another user (uid %d); the conversation is not told to it", r.path, uid)
		return regGiveUp
	}

	hosts, notes, end := r.greet(nc)
	if !hosts && !notes {
		return end
	}

	// The reader: every message is read, so that the server's writes never
	// stall; the replies go to the loop below.
	replies := make(chan proto.Msg)
	ended := make(chan struct{})
	over := make(chan struct{}) // the loop has ended
	go func() {
		defer close(ended)
		for {
			nc.SetReadDeadline(time.Now().Add(registerSilence * r.ping))
			m, err := readSmall(nc)
			if err != nil {
				return
			}
			if _, ok := proto.AsReply(m); ok && m.ID != 0 {
				select {
				case replies <- m:
				case <-over:
					return
				}
			}
		}
	}()
	defer func() {
		close(over)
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
	var up bool             // the server took a report or a notice
	var failed *proto.Reply // its err to a report
	looked := false         // sent holds the report looked at last
	told := map[*said]bool{}
	var asked *said // the notice whose answer is waited for, asked under askedID
	var askedID uint64
	flush := r.flush
	for {
		if rep, ok := r.newest(); hosts && ok && (!looked || rep != sent) {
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
		if notes && asked == nil {
			if s, n, ok := r.notes.next(told); ok {
				id++
				asked, askedID = s, id
				if !write(proto.Request(id, n)) {
					break
				}
			}
		}
		closing := flush == nil
		if asked == nil && (!notes || !r.notes.waiting()) {
			switch {
			case closing:
				return regQuit
			case failed == nil && !r.registers():
				return regIdle
			}
			if failed != nil {
				break
			}
		}
		select {
		case <-r.ctx.Done():
			return regQuit
		case <-ended:
		case <-r.kick:
			continue
		case <-flush:
			flush = nil // from here on the end of what waits is the end
			continue
		case m := <-replies:
			rp, _ := proto.AsReply(m)
			switch {
			case asked != nil && m.ID == askedID:
				if !rp.OK {
					r.logOnce("the devtools server refused a notice of the conversation: %s: %s", rp.Code, rp.Text)
				}
				r.notes.answered(asked)
				asked, up = nil, true
				continue
			case rp.OK:
				up = true
				continue
			}
			// No more reports; the notices that wait still go.
			failed, hosts = &rp, false
			continue
		case <-ping.C:
			if write(proto.Encode(proto.Ping{})) {
				continue
			}
		}
		break
	}
	switch {
	case r.ctx.Err() != nil:
		return regQuit
	case failed != nil && failed.Code == proto.CodeLimit:
		// The server keeps as many hosts as it may: one may end, so
		// asking again later can succeed.
		return regDown
	case failed != nil:
		r.logOnce("the devtools server refused the registration of the conversation: %s: %s", failed.Code, failed.Text)
		if r.refused = true; r.notes != nil {
			return regIdle
		}
		return regGiveUp
	case up:
		return regUp
	}
	return regDown
}

// greet says hello on nc as a one-shot with no pane claiming what the host
// has to send and reads the welcome within the hello's bound. It returns
// what the server takes, reports and notices, and when it takes neither the
// end of the connection. Pings before the welcome are skipped: nothing else
// comes before it.
func (r *register) greet(nc net.Conn) (hosts, notes bool, end regEnd) {
	nc.SetDeadline(time.Now().Add(r.hello))
	var caps []string
	if r.registers() {
		caps = append(caps, proto.CapAIHosts)
	}
	if r.notes != nil {
		caps = append(caps, proto.CapAINotices)
	}
	hello := proto.Hello{Gen: proto.Gen, Version: registerVersion, Caps: caps, Kind: proto.KindOneshot}
	if err := proto.WriteMsg(nc, proto.Encode(hello)); err != nil {
		return false, false, r.down()
	}
	for {
		m, err := readSmall(nc)
		if err != nil {
			return false, false, r.down()
		}
		switch m.T {
		case proto.TypeWelcome:
			var w proto.Welcome
			if m.Decode(&w) != nil {
				return false, false, r.down()
			}
			hosts = r.registers() && slices.Contains(w.Caps, proto.CapAIHosts)
			notes = r.notes != nil && slices.Contains(w.Caps, proto.CapAINotices)
			switch {
			case hosts || notes:
				nc.SetDeadline(time.Time{})
			case r.notes != nil:
				end = regOlder // it may be a newer one after an upgrade
			default:
				end = regGiveUp // an older server: left alone, quietly
			}
			return hosts, notes, end
		case proto.TypeRefuse:
			var rf proto.Refuse
			m.Decode(&rf)
			r.logOnce("the devtools server refused the registration of the conversation: %s: %s", rf.Code, rf.Text)
			return false, false, regGiveUp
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
