package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"devtools/internal/ai/harness"
)

// JSON-RPC over the app-server's stdin and stdout: one JSON object per
// line, without the "jsonrpc" field (Codex 0.174.0 leaves it out in both
// directions). The driver numbers its requests from 1 in the order it
// writes them; a pending call waits in Session.calls until the reader
// takes its response. Codex numbers its own requests (item/tool/
// requestUserInput and the approvals) from 0, and the driver answers each
// with the id it came with, raw, so an id Codex sends as a string comes
// back as one.

// RPCError is the error of a call Codex answered with a JSON-RPC error.
type RPCError struct {
	Method  string
	Code    int64
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("codex: %s failed: %s (code %d)", e.Method, e.Message, e.Code)
}

// The JSON-RPC error code of a request the driver does not serve.
const codeMethodNotFound = -32601

// call is a request of the driver's that waits for its response. then,
// when set, runs on the reader with mu held as soon as the response
// arrives, before done gets it, so that what the response starts or ends
// (a turn) is in step with the notifications around it; it gets the
// result, or the error. done gets the response, wrote the error of
// writing the request. id is the request's.
type call struct {
	id     int64
	method string
	then   func(result json.RawMessage, err error)
	done   chan callResult // buffered
	wrote  chan error      // buffered
}

type callResult struct {
	result json.RawMessage
	err    error
}

// marshalLine encodes v as one line, without escaping <, > and &.
func marshalLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// requestLine is a request of the driver's.
func requestLine(id int64, method string, params any) ([]byte, error) {
	return marshalLine(struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{id, method, params})
}

// notificationLine is a notification of the driver's without params, the
// only kind it sends (initialized).
func notificationLine(method string) ([]byte, error) {
	return marshalLine(struct {
		Method string `json:"method"`
	}{method})
}

// resultLine answers a request of Codex's.
func resultLine(id json.RawMessage, result any) ([]byte, error) {
	return marshalLine(struct {
		ID     json.RawMessage `json:"id"`
		Result any             `json:"result"`
	}{id, result})
}

// errorLine answers a request of Codex's with an error, so that Codex
// does not wait for a request the driver does not serve.
func errorLine(id json.RawMessage, code int64, msg string) ([]byte, error) {
	return marshalLine(struct {
		ID    json.RawMessage `json:"id"`
		Error rpcError        `json:"error"`
	}{id, rpcError{Code: code, Message: msg}})
}

// requestKey is the id of a request of Codex's as the Request events carry
// it: an integer as its digits, a string as it is.
func requestKey(id json.RawMessage) string {
	var s string
	if json.Unmarshal(id, &s) == nil {
		return s
	}
	return string(bytes.TrimSpace(id))
}

// startCall registers a call and queues its line. It never blocks, so it
// may be called with mu held, as it must be.
func (s *Session) startCall(method string, params any, then func(json.RawMessage, error)) (*call, error) {
	if s.ended {
		return nil, harness.ErrClosed
	}
	s.nextID++
	id := s.nextID
	line, err := requestLine(id, method, params)
	if err != nil {
		s.nextID--
		return nil, err
	}
	c := &call{id: id, method: method, then: then, done: make(chan callResult, 1)}
	s.calls[id] = c
	c.wrote = s.enqueue(line)
	return c, nil
}

// await waits for the response of a call, or for the error of writing it.
// A ctx that ends first leaves the call registered: its response is still
// taken, and dropped.
func (s *Session) await(ctx context.Context, c *call) (json.RawMessage, error) {
	wrote := c.wrote
	for {
		select {
		case r := <-c.done:
			return r.result, r.err
		case err := <-wrote:
			if err != nil {
				return nil, fmt.Errorf("codex: writing %s: %w", c.method, err)
			}
			wrote = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// callWait makes a call and waits for its response. A ctx that has ended
// already writes nothing.
func (s *Session) callWait(ctx context.Context, method string, params any, then func(json.RawMessage, error)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	c, err := s.startCall(method, params, then)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.await(ctx, c)
}

// maxLate bounds Session.late: the read-only calls given up whose answers
// may still come.
const maxLate = 64

// callRead makes a call that only reads, and changes nothing a later call
// depends on (thread/read, thread/turns/list, fuzzyFileSearch), and waits
// for its response. A ctx that ends first takes the call back (abandon),
// so that a caller that asks again and again of an app-server that does
// not answer, as an agent's view does, leaves no call nor line behind. A
// ctx that has ended already writes nothing. The calls that run the
// conversation go through callWait, whose ctx leaves them registered.
func (s *Session) callRead(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	c, err := s.startCall(method, params, nil)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	raw, err := s.await(ctx, c)
	if err != nil && ctx.Err() != nil {
		s.abandon(c)
	}
	return raw, err
}

// abandon takes back the read-only call c, whose caller has stopped
// waiting: its line, when the writer has not taken it yet, leaves the
// queue unwritten; else its id goes to late, so that its answer, should
// it come, is dropped as a late one rather than counted as unknown. A
// call answered meanwhile is left alone.
func (s *Session) abandon(c *call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls[c.id] != c {
		return
	}
	delete(s.calls, c.id)
	s.wmu.Lock()
	n := len(s.wq)
	s.wq = slices.DeleteFunc(s.wq, func(w write) bool { return w.done == c.wrote })
	unwritten := len(s.wq) < n
	s.wmu.Unlock()
	if unwritten {
		return
	}
	if s.late == nil {
		s.late = map[int64]string{}
	}
	if len(s.late) >= maxLate {
		delete(s.late, slices.Min(slices.Collect(maps.Keys(s.late))))
	}
	s.late[c.id] = c.method
}

// onResponse hands a response to its call. mu is held. A response to no
// call of the driver's is counted as unknown, but for the late answer of
// a call given up (abandon), which is dropped.
func (s *Session) onResponse(m rpcMessage, line []byte) {
	id, err := strconv.ParseInt(string(bytes.TrimSpace(m.ID)), 10, 64)
	c := s.calls[id]
	if method, ok := s.late[id]; err == nil && c == nil && ok {
		delete(s.late, id)
		s.frames.Known("late response " + method)
		return
	}
	if err != nil || c == nil {
		s.frames.Unknown("response", line)
		return
	}
	delete(s.calls, id)
	s.frames.Known("response " + c.method)
	r := callResult{result: m.Result}
	if m.Error != nil {
		r = callResult{err: &RPCError{Method: c.method, Code: m.Error.Code, Message: m.Error.Message}}
	}
	if c.then != nil {
		c.then(r.result, r.err)
	}
	c.done <- r
}

// enqueue queues a line for the writer and returns the channel its write
// error arrives on. It never blocks.
func (s *Session) enqueue(line []byte) chan error {
	return s.enqueueWrite(write{line: line, done: make(chan error, 1)})
}

func (s *Session) enqueueWrite(w write) chan error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.wq = append(s.wq, w)
	s.wcond.Broadcast()
	return w.done
}

// write is one line for the writer, or the closing of stdin.
type write struct {
	line       []byte
	closeWrite bool
	done       chan error // buffered; nil when nobody waits
}

// writer writes the queued lines to stdin, in order, and is the only
// goroutine that writes there. After a write error, or once stdin is
// closed, every later line fails with that error.
func (s *Session) writer() {
	for {
		s.wmu.Lock()
		for len(s.wq) == 0 {
			s.wcond.Wait()
		}
		w := s.wq[0]
		s.wq = s.wq[1:]
		err := s.werr
		s.wmu.Unlock()
		if w.line == nil && !w.closeWrite {
			return // the stop marker of finish
		}
		if err == nil {
			if w.closeWrite {
				err = s.pipe.CloseWrite()
			} else {
				_, err = s.pipe.Write(w.line)
			}
			s.wmu.Lock()
			switch {
			case err != nil && s.werr == nil:
				s.werr = err
			case w.closeWrite && s.werr == nil:
				s.werr = harness.ErrClosed
			}
			s.wmu.Unlock()
		}
		if w.done != nil {
			w.done <- err
		}
	}
}
