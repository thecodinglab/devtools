package phone

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"syscall"
	"time"

	"devtools/internal/proto"
)

// conversation with the devtools server of this machine, as a one-shot
// connection of its own that no window counts.

// server is one such connection.
type server struct {
	conn    net.Conn
	welcome proto.Welcome
	next    uint64
}

// serverCaps are the capabilities this package claims: what it asks for.
var serverCaps = []string{proto.CapStateGet, proto.CapAIHosts, proto.CapAIOpen}

// errNoServer: nothing listens at the server's socket.
var errNoServer = errors.New("no devtools server runs on the machine")

// dialServer connects to the server and reads its welcome. ctx bounds the
// connection for as long as it lasts.
func dialServer(ctx context.Context, version string) (*server, error) {
	socket, err := proto.SocketPath()
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, errNoServer
	}
	if err != nil {
		return nil, err
	}
	if t, ok := ctx.Deadline(); ok {
		conn.SetDeadline(t)
	} else {
		conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	s := &server{conn: conn}
	hello := proto.Hello{Gen: proto.Gen, Version: version, Caps: serverCaps, Kind: proto.KindOneshot}
	if err := proto.WriteMsg(conn, proto.Encode(hello)); err != nil {
		conn.Close()
		return nil, err
	}
	m, err := s.read(func(m proto.Msg) bool { return m.T == proto.TypeWelcome })
	if err == nil {
		err = m.Decode(&s.welcome)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return s, nil
}

func (s *server) Close() { s.conn.Close() }

func (s *server) has(c string) bool { return slices.Contains(s.welcome.Caps, c) }

// read returns the next message want takes, answering pings.
func (s *server) read(want func(proto.Msg) bool) (proto.Msg, error) {
	for {
		m, err := proto.ReadMsg(s.conn)
		if err != nil {
			return m, err
		}
		switch {
		case m.T == proto.TypeRefuse:
			var r proto.Refuse
			m.Decode(&r)
			return m, errors.New(r.Text)
		case m.T == proto.TypePing:
			if err := proto.WriteMsg(s.conn, proto.Encode(proto.Pong{})); err != nil {
				return m, err
			}
		case want(m):
			return m, nil
		}
	}
}

// ask sends req and decodes its reply into reply. An err of the server is
// a *CallError with its code.
func (s *server) ask(req proto.Typed, reply any) error {
	s.next++
	id := s.next
	if err := proto.WriteMsg(s.conn, proto.Request(id, req)); err != nil {
		return err
	}
	m, err := s.read(func(m proto.Msg) bool { return m.ID == id })
	if err != nil {
		return err
	}
	if m.T == proto.TypeErr {
		r, _ := proto.AsReply(m)
		return &CallError{r.Code, r.Text}
	}
	return m.Decode(reply)
}

// snapshot asks for the server's state.
func (s *server) snapshot() (proto.Snapshot, error) {
	var snap proto.Snapshot
	err := s.ask(proto.StateGet{}, &snap)
	return snap, err
}
