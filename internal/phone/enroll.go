package phone

import (
	"context"
	"io"
	"net"
	"time"

	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// The pairing: `devtools pair` waits at <state>/phone/pair.sock, and
// `devtools phone enroll`, the forced command of the throwaway key, passes
// the messages of the app to it and its answers back. All of the state is
// in the one that waits.

// typeEnrollBegin is the first message of the messenger to the pairing,
// between two programs of this machine: it names the pairing its key line
// was written for. An ok lets the messenger say that it is ready.
const typeEnrollBegin = "enroll.begin"

type enrollBegin struct {
	Pairing string `json:"pairing"`
}

func (enrollBegin) Type() string { return typeEnrollBegin }

// enrollSilence bounds an enrolment that says nothing: the pairing, which
// has its own bounds, closes the socket long before.
const enrollSilence = 15 * time.Minute

// Enroll is `devtools phone enroll --pairing <pairing>`, the forced
// command of a throwaway key.
func (o *Options) Enroll(pairing, command string, stdin io.Reader, stdout io.Writer) int {
	cmd, err := phonewire.ParseCommand(command)
	if err != nil || cmd.Word != phonewire.WordEnroll || !phonewire.ValidID(pairing) {
		return refuse(stdout, &CallError{phonewire.ErrUsage, phonewire.ErrCommand.Error()})
	}
	expired := &CallError{phonewire.ErrExpired, "this pairing is over: run devtools pair on the machine again"}
	conn, err := net.DialTimeout("unix", o.Dir.path(phonewire.PairSocket), 5*time.Second)
	if err != nil {
		return refuse(stdout, expired)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := proto.WriteMsg(conn, proto.Request(1, enrollBegin{pairing})); err != nil {
		return refuse(stdout, expired)
	}
	if m, err := proto.ReadMsg(conn); err != nil || m.T != proto.TypeOK {
		return refuse(stdout, expired)
	}
	conn.SetDeadline(time.Time{})
	if ready(stdout) != nil {
		return 1
	}
	if !pump(stdin, stdout, conn, enrollSilence) {
		return 1
	}
	return 0
}

// enrollment is one channel of the pairing, from the side that waits.
type enrollment struct {
	conn net.Conn
	msgs chan proto.Msg // what the app sent, closed at its end
}

// accept takes the channels of ln that name the pairing, until ln is
// closed.
func accept(ctx context.Context, ln net.Listener, pairing string, came chan<- *enrollment) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			var begin enrollBegin
			m, err := proto.ReadMsg(conn)
			if err != nil || m.T != typeEnrollBegin || m.Decode(&begin) != nil || begin.Pairing != pairing {
				proto.WriteMsg(conn, proto.ErrReply(max(m.ID, 1), phonewire.ErrExpired, "this pairing is over"))
				conn.Close()
				return
			}
			if proto.WriteMsg(conn, proto.OKReply(m.ID, struct{}{})) != nil {
				conn.Close()
				return
			}
			conn.SetDeadline(time.Time{})
			e := &enrollment{conn: conn, msgs: make(chan proto.Msg)}
			select {
			case came <- e:
			case <-ctx.Done():
				conn.Close()
				return
			}
			defer close(e.msgs)
			for {
				m, err := proto.ReadMsg(conn)
				if err != nil {
					return
				}
				select {
				case e.msgs <- m:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
}

// send writes m to the app within a few seconds.
func (e *enrollment) send(m proto.Msg) error {
	e.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return proto.WriteMsg(e.conn, m)
}
