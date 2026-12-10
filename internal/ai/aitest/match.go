package aitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// The recordings normalize every id consistently within a file (P0
// results, section 5), so an id is told by its form:
//
//   - a UUID 00000000-0000-4000-8000-0000000000NN,
//   - a word and four digits: req_0001, msg_0010, toolu_0020, call_0004,
//   - the integer "id" of a JSON-RPC frame (codex, MCP).
//
// A Binder binds each normalized id, on first sight, to the value the
// client really used, and from then on holds the client to it and puts it
// into the harness's later lines. An id first seen in a harness line was
// chosen by the harness: it binds to itself, so the client must echo it.
// In a client line only a field that holds an id (idKey) binds: elsewhere,
// a prompt or a tool argument that looks like an id is compared as it is,
// with the ids bound so far in place.
var (
	uuidForm   = regexp.MustCompile(`^00000000-0000-4000-8000-[0-9]{12}$`)
	wordForm   = regexp.MustCompile(`^[a-z]+_[0-9]{4}$`)
	uuidInText = regexp.MustCompile(`00000000-0000-4000-8000-[0-9]{12}`)
)

// isIDForm reports whether a whole JSON string is a normalized id.
func isIDForm(s string) bool { return uuidForm.MatchString(s) || wordForm.MatchString(s) }

// idKey reports whether an object key names an id, or a list of them, as
// the protocols spell it: id, request_id, tool_use_id, uuid, threadId,
// claudecode/toolUseId, user_message_uuids.
func idKey(k string) bool {
	k = strings.TrimSuffix(k, "s")
	l := strings.ToLower(k)
	return l == "id" || strings.HasSuffix(l, "_id") || strings.HasSuffix(k, "Id") || strings.HasSuffix(l, "uuid")
}

// Binder holds the bindings of one transcript. JSON-RPC integer ids live
// in two spaces: the client numbers its requests (a > line with a method,
// a < line answering it) and the harness numbers its own (a < line with a
// method, a > line answering it); the same number in the two spaces is two
// ids. Two normalized ids never bind to one value, so a driver's id
// generator in a codec test should not hand out the recording's own values
// for ids the harness chose (harness.CountingIDs(1000) stays clear of
// them). A Binder is not safe for concurrent use.
type Binder struct {
	fwd map[string]string // key of a normalized id -> the JSON of its value
	rev map[string]string // space and JSON of a value -> the key bound to it
}

// NewBinder returns a Binder without bindings.
func NewBinder() *Binder {
	return &Binder{fwd: map[string]string{}, rev: map[string]string{}}
}

// Bound returns the value a normalized id is bound to: a string id is
// named as it is (req_0001) and its value returned unquoted; an integer id
// is named with its space ("client:3", "harness:0") and its value returned
// as JSON.
func (b *Binder) Bound(id string) (string, bool) {
	v, ok := b.fwd["s:"+id]
	if !ok {
		v, ok = b.fwd[id]
	}
	if !ok {
		return "", false
	}
	if s, err := strconv.Unquote(v); err == nil {
		return s, true
	}
	return v, true
}

// space returns the key prefix of a value's space: "s" for strings,
// "client" or "harness" for the integer ids of JSON-RPC.
func space(key string) string {
	sp, _, _ := strings.Cut(key, ":")
	return sp
}

// tx is a set of new bindings that is kept only when a whole line matches.
// refs are the strings of the line that may refer to its ids, compared
// once the whole line is bound.
type tx struct {
	b    *Binder
	fwd  map[string]string
	rev  map[string]string
	refs []ref
	// subset lets an object of got have keys want does not name
	// (MatchSubset).
	subset bool
}

// ref is a string comparison left until the ids of the line are bound.
type ref struct {
	path, want, got string
}

func (b *Binder) begin() *tx {
	return &tx{b: b, fwd: map[string]string{}, rev: map[string]string{}}
}

func (t *tx) lookup(key string) (string, bool) {
	if v, ok := t.fwd[key]; ok {
		return v, true
	}
	v, ok := t.b.fwd[key]
	return v, ok
}

// bind binds key to the JSON value v, or checks it against its binding.
func (t *tx) bind(key, v string) error {
	if have, ok := t.lookup(key); ok {
		if have != v {
			return fmt.Errorf("the id %s is bound to %s, not %s", strings.TrimPrefix(key, "s:"), have, v)
		}
		return nil
	}
	rk := space(key) + ":" + v
	other, ok := t.rev[rk]
	if !ok {
		other, ok = t.b.rev[rk]
	}
	if ok && other != key {
		return fmt.Errorf("%s is used for both %s and %s", v, strings.TrimPrefix(other, "s:"), strings.TrimPrefix(key, "s:"))
	}
	t.fwd[key], t.rev[rk] = v, key
	return nil
}

func (t *tx) commit() {
	for k, v := range t.fwd {
		t.b.fwd[k] = v
	}
	for k, v := range t.rev {
		t.b.rev[k] = v
	}
}

// rpcSpace returns the space of the integer "id" of a top-level frame, or
// "" when the frame has no integer id. fromClient says who wrote it.
func rpcSpace(n *node, fromClient bool) string {
	if n.kind != 'o' {
		return ""
	}
	id := n.get("id")
	if id == nil || id.kind != 'n' {
		return ""
	}
	if _, err := strconv.ParseInt(id.str, 10, 64); err != nil {
		return ""
	}
	request := n.get("method") != nil
	if request == fromClient {
		return "client"
	}
	return "harness"
}

// Match compares what the client wrote (got) with the line the transcript
// expects (want), structurally: objects by key in any order, arrays by
// element, numbers by value. A normalized id in want, in a field that holds
// ids (idKey) or as the integer id of a JSON-RPC frame, binds to the value
// at the same place in got, or must equal the value it is bound to; the id
// of a JSON-RPC frame must be an integer or a string. Elsewhere a bound id,
// whole or a UUID inside a longer string, is replaced before the strings
// are compared, whichever key of the line binds it. On a mismatch it
// returns an error naming the JSON path, and binds nothing.
func (b *Binder) Match(want, got []byte) error {
	w, err := parseNode(want)
	if err != nil {
		return fmt.Errorf("the expected line: %v", err)
	}
	g, err := parseNode(got)
	if err != nil {
		return fmt.Errorf("the client wrote no JSON: %v", err)
	}
	t := b.begin()
	sp := rpcSpace(w, true)
	if sp != "" {
		gid := g.get("id")
		if g.kind != 'o' || gid == nil {
			return fmt.Errorf("$: the client wrote no id, want one for %s", w.get("id").str)
		}
		if !rpcID(gid) {
			return fmt.Errorf("$.id: want an integer or a string, got %s", gid.json())
		}
		if err := t.bind(sp+":"+w.get("id").str, gid.json()); err != nil {
			return fmt.Errorf("$.id: %v", err)
		}
	}
	if err := t.match("$", "", w, g, sp != ""); err != nil {
		return err
	}
	return t.finish()
}

// finish compares the strings left until the line was bound, and keeps
// the line's bindings when they all match.
func (t *tx) finish() error {
	for _, r := range t.refs {
		if want := t.resolve(r.want); want != r.got {
			return fmt.Errorf("%s: want %s, got %s", r.path, quote(want), quote(r.got))
		}
	}
	t.commit()
	return nil
}

// MatchSubset is Match for a value that may say more than want: an object
// of got may have keys that want does not name, at every depth, while
// every key want names must be there and match; arrays still match element
// by element, and ids bind as in Match, but no key is taken for the id of
// a JSON-RPC frame. It is how the mcp directive holds a tool's result to
// its expect (mcpcall.go): a result names its machine, its usage and more
// that a scenario need not spell out.
func (b *Binder) MatchSubset(want, got []byte) error {
	w, err := parseNode(want)
	if err != nil {
		return fmt.Errorf("the expected value: %v", err)
	}
	g, err := parseNode(got)
	if err != nil {
		return fmt.Errorf("the value is no JSON: %v", err)
	}
	t := b.begin()
	t.subset = true
	if err := t.match("$", "", w, g, false); err != nil {
		return err
	}
	return t.finish()
}

// rpcID reports whether a JSON-RPC id is of a form the protocols use: an
// integer or a string.
func rpcID(n *node) bool {
	if n.kind == 's' {
		return true
	}
	if n.kind != 'n' {
		return false
	}
	_, err := strconv.ParseInt(n.str, 10, 64)
	return err == nil
}

// resolve returns a string of the transcript as the client is expected to
// write it: a whole id bound so far is replaced by its value, and so is a
// bound UUID inside a longer string.
func (t *tx) resolve(s string) string {
	if isIDForm(s) {
		if v, ok := t.lookup("s:" + s); ok {
			if u, err := strconv.Unquote(v); err == nil {
				return u
			}
		}
		return s
	}
	return t.substituteText(s)
}

// match compares w with g at path; key is the object key w is under (an
// array's elements are under the array's), and skipID leaves out the "id"
// key of an object, which Match has bound already. A string that may
// refer to an id is put into refs, to be compared once the whole line is
// bound, so the order of the keys does not matter.
func (t *tx) match(path, key string, w, g *node, skipID bool) error {
	if w.kind == 's' && isIDForm(w.str) && idKey(key) {
		if g.kind != 's' {
			return fmt.Errorf("%s: want the id %s, got %s", path, w.str, g.json())
		}
		if err := t.bind("s:"+w.str, g.json()); err != nil {
			return fmt.Errorf("%s: %v", path, err)
		}
		return nil
	}
	if w.kind != g.kind {
		return fmt.Errorf("%s: want %s, got %s", path, w.json(), g.json())
	}
	switch w.kind {
	case 's':
		if isIDForm(w.str) || uuidInText.MatchString(w.str) {
			t.refs = append(t.refs, ref{path, w.str, g.str})
		} else if w.str != g.str {
			return fmt.Errorf("%s: want %s, got %s", path, quote(w.str), quote(g.str))
		}
	case 'n':
		if !sameNumber(w.str, g.str) {
			return fmt.Errorf("%s: want %s, got %s", path, w.str, g.str)
		}
	case 'b', 'z':
		if w.str != g.str {
			return fmt.Errorf("%s: want %s, got %s", path, w.str, g.str)
		}
	case 'a':
		if len(w.elems) != len(g.elems) {
			return fmt.Errorf("%s: want %d elements, got %d", path, len(w.elems), len(g.elems))
		}
		for i := range w.elems {
			if err := t.match(fmt.Sprintf("%s[%d]", path, i), key, w.elems[i], g.elems[i], false); err != nil {
				return err
			}
		}
	case 'o':
		for i, k := range w.keys {
			if skipID && k == "id" {
				continue // bound by Match
			}
			gv := g.get(k)
			if gv == nil {
				return fmt.Errorf("%s: the key %q is missing", path, k)
			}
			if err := t.match(path+"."+k, k, w.vals[i], gv, false); err != nil {
				return err
			}
		}
		for _, k := range g.keys {
			if t.subset {
				break
			}
			if w.get(k) == nil {
				return fmt.Errorf("%s: the key %q is not expected", path, k)
			}
		}
	}
	return nil
}

// substituteText replaces every bound UUID inside a longer string with the
// string it is bound to.
func (t *tx) substituteText(s string) string {
	return uuidInText.ReplaceAllStringFunc(s, func(id string) string {
		if v, ok := t.lookup("s:" + id); ok {
			if u, err := strconv.Unquote(v); err == nil {
				return u
			}
		}
		return id
	})
}

// Substitute rewrites a harness line for the client: every normalized id
// bound to a value the client used is replaced by that value, inside longer
// strings too for UUIDs; an id seen for the first time binds to itself.
// Keys keep their order. A line that needs no replacement comes back as
// it is.
func (b *Binder) Substitute(line []byte) ([]byte, error) {
	n, err := parseNode(line)
	if err != nil {
		return nil, err
	}
	t := b.begin()
	changed := false
	if sp := rpcSpace(n, false); sp != "" {
		id := n.get("id")
		key := sp + ":" + id.str
		if v, ok := t.lookup(key); ok {
			if v != id.str {
				parsed, err := parseNode([]byte(v))
				if err != nil {
					return nil, err
				}
				*id = *parsed
				changed = true
			}
		} else if err := t.bind(key, id.str); err != nil {
			return nil, err
		}
	}
	if err := t.substitute(n, &changed); err != nil {
		return nil, err
	}
	t.commit()
	if !changed {
		return line, nil
	}
	var buf bytes.Buffer
	n.encode(&buf)
	return buf.Bytes(), nil
}

func (t *tx) substitute(n *node, changed *bool) error {
	switch n.kind {
	case 's':
		if isIDForm(n.str) {
			key := "s:" + n.str
			if v, ok := t.lookup(key); ok {
				if v != quote(n.str) {
					parsed, err := parseNode([]byte(v))
					if err != nil {
						return err
					}
					*n = *parsed
					*changed = true
				}
				return nil
			}
			return t.bind(key, quote(n.str))
		}
		if s := t.substituteText(n.str); s != n.str {
			n.str = s
			*changed = true
		}
	case 'a':
		for _, e := range n.elems {
			if err := t.substitute(e, changed); err != nil {
				return err
			}
		}
	case 'o':
		for _, v := range n.vals {
			if err := t.substitute(v, changed); err != nil {
				return err
			}
		}
	}
	return nil
}

// SubstituteText returns a client line of the transcript with the ids
// bound so far replaced, as the client is expected to write it. Ids not
// yet bound stay as they are.
func (b *Binder) SubstituteText(line string) string {
	n, err := parseNode([]byte(line))
	if err != nil {
		return line
	}
	t := b.begin()
	if sp := rpcSpace(n, true); sp != "" {
		if v, ok := t.lookup(sp + ":" + n.get("id").str); ok {
			if parsed, err := parseNode([]byte(v)); err == nil {
				*n.get("id") = *parsed
			}
		}
	}
	t.replaceBound(n)
	var buf bytes.Buffer
	n.encode(&buf)
	return buf.String()
}

// replaceBound replaces bound ids without binding new ones.
func (t *tx) replaceBound(n *node) {
	switch n.kind {
	case 's':
		if isIDForm(n.str) {
			if v, ok := t.lookup("s:" + n.str); ok {
				if parsed, err := parseNode([]byte(v)); err == nil {
					*n = *parsed
				}
			}
			return
		}
		n.str = t.substituteText(n.str)
	case 'a':
		for _, e := range n.elems {
			t.replaceBound(e)
		}
	case 'o':
		for _, v := range n.vals {
			t.replaceBound(v)
		}
	}
}

// sameNumber compares two JSON numbers by value.
func sameNumber(a, b string) bool {
	if a == b {
		return true
	}
	x, okx := new(big.Float).SetString(a)
	y, oky := new(big.Float).SetString(b)
	return okx && oky && x.Cmp(y) == 0
}

// node is a JSON value that keeps the order of its object keys, so a
// substituted line reads like the recorded one. kind is one of o (object),
// a (array), s (string), n (number; str is its literal), b (true or false;
// str is the literal) and z (null).
type node struct {
	kind  byte
	str   string
	keys  []string
	vals  []*node
	elems []*node
}

func (n *node) get(key string) *node {
	for i, k := range n.keys {
		if k == key {
			return n.vals[i]
		}
	}
	return nil
}

func parseNode(data []byte) (*node, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	n, err := readNode(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return n, nil
}

func readNode(d *json.Decoder) (*node, error) {
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			n := &node{kind: 'o'}
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				val, err := readNode(d)
				if err != nil {
					return nil, err
				}
				n.keys = append(n.keys, kt.(string))
				n.vals = append(n.vals, val)
			}
			_, err := d.Token()
			return n, err
		case '[':
			n := &node{kind: 'a', elems: []*node{}}
			for d.More() {
				e, err := readNode(d)
				if err != nil {
					return nil, err
				}
				n.elems = append(n.elems, e)
			}
			_, err := d.Token()
			return n, err
		}
		return nil, fmt.Errorf("unexpected %v", v)
	case string:
		return &node{kind: 's', str: v}, nil
	case json.Number:
		return &node{kind: 'n', str: v.String()}, nil
	case bool:
		return &node{kind: 'b', str: strconv.FormatBool(v)}, nil
	case nil:
		return &node{kind: 'z', str: "null"}, nil
	}
	return nil, fmt.Errorf("unexpected token %v", tok)
}

// quote encodes a string as JSON without escaping <, > and &.
func quote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

func (n *node) json() string {
	var buf bytes.Buffer
	n.encode(&buf)
	return buf.String()
}

// encode writes n as compact JSON, keys in their order.
func (n *node) encode(buf *bytes.Buffer) {
	switch n.kind {
	case 'o':
		buf.WriteByte('{')
		for i, k := range n.keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(quote(k))
			buf.WriteByte(':')
			n.vals[i].encode(buf)
		}
		buf.WriteByte('}')
	case 'a':
		buf.WriteByte('[')
		for i, e := range n.elems {
			if i > 0 {
				buf.WriteByte(',')
			}
			e.encode(buf)
		}
		buf.WriteByte(']')
	case 's':
		buf.WriteString(quote(n.str))
	default:
		buf.WriteString(n.str)
	}
}
