package remote

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"devtools/internal/proto"
	"devtools/internal/session"
)

// Injection points of the tests: where the refusal of a terminal goes, and
// the clock of the 60 s silence.
var (
	bridgeStderr io.Writer = os.Stderr
	bridgeClock  clock     = realClock{}
)

// Bridge is the body of "devtools bridge" (3.5.2, 4.4) and returns its exit
// status. It connects to socket, the state socket of this machine and
// nothing else: no byte it reads ever names where it connects (SEC2). Then
// it writes the ready line and copies bytes both ways untouched, but for
// the hello, whose agent and remote it sets (withAgent).
//
//   - stdin is a terminal: a line on stderr, 2;
//   - socket cannot be reached: "devtools-bridge-error no-server <text>", 1;
//   - end of stdin or of the socket: 0;
//   - 60 s without a byte on stdin (the client pings every 5 s): 1.
func Bridge(stdin io.Reader, stdout io.Writer, socket string, stdinIsTerminal bool, agent string) int {
	if stdinIsTerminal {
		fmt.Fprintln(bridgeStderr, "devtools bridge is run by devtools over ssh, not by hand")
		return 2
	}
	if !filepath.IsAbs(socket) {
		return bridgeError(stdout, "the state socket "+socket+" is not an absolute path")
	}
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return bridgeError(stdout, "no devtools server answers at "+socket+": "+rootCause(err))
	}
	defer conn.Close()
	if _, err := io.WriteString(stdout, readyLine+"\n"); err != nil {
		return 1
	}

	clk := bridgeClock
	var lastIn atomic.Int64
	lastIn.Store(clk.Now().UnixNano())
	result := make(chan int, 2)

	go func() { // the client to the server
		// The first message is the hello: its agent becomes this login's,
		// and it says remote.
		hello, err := proto.ReadMsg(stdin)
		if err != nil {
			result <- 0 // the client is gone, or sent no hello the server would take
			return
		}
		lastIn.Store(clk.Now().UnixNano())
		if proto.WriteMsg(conn, withAgent(hello, agent)) != nil {
			result <- 0 // the socket closed
			return
		}
		buf := make([]byte, 32<<10)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				lastIn.Store(clk.Now().UnixNano())
				if _, werr := conn.Write(buf[:n]); werr != nil {
					result <- 0 // the socket closed
					return
				}
			}
			if err != nil {
				result <- 0 // end of stdin, or the client is gone
				return
			}
		}
	}()
	go func() { // the server to the client
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if _, werr := stdout.Write(buf[:n]); werr != nil {
					result <- 1 // nobody reads what the server sends
					return
				}
			}
			if err != nil {
				result <- 0 // the socket closed
				return
			}
		}
	}()

	for {
		since := clk.Now().Sub(time.Unix(0, lastIn.Load()))
		if since >= bridgeSilence {
			return 1
		}
		select {
		case code := <-result:
			return code
		case <-clk.After(bridgeSilence - since):
		}
	}
}

// bridgeError writes the error line of 4.4 and returns 1.
func bridgeError(stdout io.Writer, text string) int {
	fmt.Fprintf(stdout, "%s%s %s\n", errorPrefix, NoServer, session.Sanitize(text, session.MaxText))
	return 1
}

// withAgent is the hello m with agent as its agent, or without one for "",
// and with remote true: whatever the client wrote there, a connection the
// bridge relays comes from another machine, and the server takes what
// only a program of its own machine may do (the nesting check, a pane of
// a one-shot, ai.host) by that flag alone. Every other field stays as the
// client wrote it, also one this build does not know. A message that is
// not a hello, or not an object, stays as it is: the server refuses it.
func withAgent(m proto.Msg, agent string) proto.Msg {
	if m.T != proto.TypeHello {
		return m
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(m.Body, &fields) != nil || fields == nil {
		return m
	}
	// every spelling the decoder would take for it (encoding/json matches
	// field names regardless of case)
	for k := range fields {
		if strings.EqualFold(k, "agent") || strings.EqualFold(k, "remote") {
			delete(fields, k)
		}
	}
	fields["remote"] = json.RawMessage("true")
	if agent != "" {
		v, err := json.Marshal(agent)
		if err != nil {
			return m
		}
		fields["agent"] = v
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return m
	}
	return proto.Msg{T: m.T, ID: m.ID, Body: body}
}

// BridgeAgent is the agent devtools bridge puts in the hello it passes on:
// sock, the SSH_AUTH_SOCK of its ssh login, when that is an absolute path.
// None for a login from this machine to itself (conn, SSH_CONNECTION,
// names the same address twice): the agent it forwards would lead back to
// the one the server hands out, round and round.
func BridgeAgent(sock, conn string) string {
	if !filepath.IsAbs(sock) {
		return ""
	}
	if f := strings.Fields(conn); len(f) == 4 && f[0] == f[2] {
		return ""
	}
	return sock
}
