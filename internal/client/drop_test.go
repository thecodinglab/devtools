package client_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/client"
	"devtools/internal/client/clienttest"
	"devtools/internal/clipboard"
	"devtools/internal/fleet"
	"devtools/internal/proto"
)

// withClipboard is opts whose clipboard holds c, or fails with err; reads
// counts the reads.
func withClipboard(c clipboard.Content, err error, reads *int) client.Options {
	return client.Options{Clipboard: func(context.Context) (clipboard.Content, error) {
		if reads != nil {
			*reads++
		}
		return c, err
	}}
}

// showOn is showOne for a session of machine ("" this one).
func showOn(t *testing.T, opts client.Options, machine string) *clienttest.Driver {
	t.Helper()
	d := clienttest.New(t, opts)
	s := snapshot("", proto.Pane{ID: "p1"})
	d.F.SetState(s)
	if machine == "" {
		d.Update(online())
	} else {
		d.Update(online(fleet.MachineState{Name: machine, Host: machine, State: "online"}))
	}
	d.Update(shown(machine, s))
	d.Update(frame("p1", 1, 80, 23, true))
	return d
}

func pasteFileKey(d *clienttest.Driver) {
	d.Key("ctrl+space")
	d.Key("]")
}

// lastDropRequest is the last request the client sent, which must be of typ,
// decoded into v.
func lastDropRequest(t *testing.T, d *clienttest.Driver, typ string, v any) proto.Msg {
	t.Helper()
	rs := d.F.Requests()
	if len(rs) == 0 {
		t.Fatalf("no request, want %s", typ)
	}
	m := rs[len(rs)-1]
	if m.T != typ {
		t.Fatalf("the last request is %s, want %s", m.T, typ)
	}
	if err := m.Decode(v); err != nil {
		t.Fatal(err)
	}
	return m
}

func notice(d *clienttest.Driver) string { return client.ChromeStateOf(d.M).Notice }

func TestPasteFileSendsTheClipboardAndPastesItsPath(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nimage")
	d := showOn(t, withClipboard(clipboard.Content{Files: []clipboard.File{{Name: "clipboard.png", Data: png}}}, nil, nil), "macmini")
	pasteFileKey(d)

	var put proto.DropPut
	m := lastDropRequest(t, d, proto.TypeDropPut, &put)
	if put.Drop != "" || put.Name != "clipboard.png" || put.Append || !bytes.Equal(put.Data, png) {
		t.Fatalf("drop.put %+v", put)
	}
	d.Reply(proto.OKReply(m.ID, proto.DropPutResult{Drop: "00112233445566aa"}))
	var paste proto.DropPaste
	m = lastDropRequest(t, d, proto.TypeDropPaste, &paste)
	if paste != (proto.DropPaste{Drop: "00112233445566aa", Pane: "p1"}) {
		t.Fatalf("drop.paste %+v", paste)
	}
	d.Reply(proto.OKReply(m.ID, proto.DropPasteResult{Paths: []string{"/run/x/clipboard.png"}}))
	if n := notice(d); n != "" {
		t.Fatalf("notice %q after a small paste", n)
	}
	if in := d.F.Inputs(); len(in) != 0 {
		t.Fatalf("the client typed into the pane itself: %v", in)
	}
}

func TestALargeClipboardGoesInChunksOneAfterTheOther(t *testing.T) {
	big := make([]byte, 2*proto.MaxDropChunk+5)
	for i := range big {
		big[i] = byte(i)
	}
	files := []clipboard.File{{Name: "a.pdf", Data: big}, {Name: "empty.txt"}, {Name: "b.txt", Data: []byte("b")}}
	d := showOn(t, withClipboard(clipboard.Content{Files: files}, nil, nil), "macmini")
	pasteFileKey(d)
	if n := notice(d); n != "Sending 2.0 MiB to macmini…" {
		t.Fatalf("notice %q", n)
	}
	type want struct {
		name   string
		append bool
		size   int
	}
	var got []byte
	for i, w := range []want{
		{"a.pdf", false, proto.MaxDropChunk}, {"a.pdf", true, proto.MaxDropChunk}, {"a.pdf", true, 5},
		{"empty.txt", false, 0}, {"b.txt", false, 1},
	} {
		if n := len(d.F.Requests()); n != i+1 {
			t.Fatalf("chunk %d: %d requests sent, want one at a time", i, n)
		}
		var put proto.DropPut
		m := lastDropRequest(t, d, proto.TypeDropPut, &put)
		if put.Name != w.name || put.Append != w.append || len(put.Data) != w.size || (i > 0) != (put.Drop == "d") {
			t.Fatalf("chunk %d: %s append=%t %d bytes in %q", i, put.Name, put.Append, len(put.Data), put.Drop)
		}
		if put.Name == "a.pdf" {
			got = append(got, put.Data...)
		}
		d.Reply(proto.OKReply(m.ID, proto.DropPutResult{Drop: "d"}))
	}
	if !bytes.Equal(got, big) {
		t.Fatal("the chunks do not make the file")
	}
	var paste proto.DropPaste
	lastDropRequest(t, d, proto.TypeDropPaste, &paste)
}

func TestCopiedFilesOfThisMachineArePastedAsTheirPaths(t *testing.T) {
	d := showOn(t, withClipboard(clipboard.Content{Paths: []string{"/home/u/shot.png", "/home/u/my notes.txt"}}, nil, nil), "")
	pasteFileKey(d)
	if rs := d.F.Requests(); len(rs) != 0 {
		t.Fatalf("requests %v for files of this machine", rs)
	}
	in := d.F.Inputs()
	if len(in) != 1 || in[0].T != proto.TypeInputPaste {
		t.Fatalf("inputs %v, want one paste", in)
	}
	var p proto.Paste
	in[0].Decode(&p)
	if p.Pane != "p1" || p.Text != "/home/u/shot.png '/home/u/my notes.txt'" || p.More {
		t.Fatalf("paste %+v", p)
	}
}

func TestCopiedFilesAreSentToAnotherMachine(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.png"), filepath.Join(dir, "b.txt")
	os.WriteFile(a, []byte("A"), 0o600)
	os.WriteFile(b, []byte("B"), 0o600)
	d := showOn(t, withClipboard(clipboard.Content{Paths: []string{a, b}}, nil, nil), "macmini")
	pasteFileKey(d)
	var put proto.DropPut
	m := lastDropRequest(t, d, proto.TypeDropPut, &put)
	if put.Name != "a.png" || string(put.Data) != "A" {
		t.Fatalf("first file %+v", put)
	}
	d.Reply(proto.OKReply(m.ID, proto.DropPutResult{Drop: "d"}))
	lastDropRequest(t, d, proto.TypeDropPut, &put)
	if put.Name != "b.txt" || string(put.Data) != "B" || put.Drop != "d" {
		t.Fatalf("second file %+v", put)
	}
	if in := d.F.Inputs(); len(in) != 0 {
		t.Fatalf("local paths reached a pane of another machine: %v", in)
	}

	// a folder is not sent
	d = showOn(t, withClipboard(clipboard.Content{Paths: []string{a, dir}}, nil, nil), "macmini")
	pasteFileKey(d)
	if n := notice(d); n != "Not pasted: "+filepath.Base(dir)+" is a folder" {
		t.Fatalf("notice %q", n)
	}
	if rs := d.F.Requests(); len(rs) != 0 {
		t.Fatalf("requests %v for a folder", rs)
	}
}

func TestPasteFileSaysWhyNothingWasPasted(t *testing.T) {
	d := showOn(t, withClipboard(clipboard.Content{}, clipboard.ErrEmpty, nil), "")
	pasteFileKey(d)
	if n := notice(d); n != "Not pasted: the clipboard is empty" {
		t.Fatalf("notice %q", n)
	}

	d = showOn(t, withClipboard(clipboard.Content{}, errors.New("wl-paste: cannot connect to wayland"), nil), "")
	pasteFileKey(d)
	if n := notice(d); n != "Not pasted: wl-paste: cannot connect to wayland" {
		t.Fatalf("notice %q", n)
	}

	files := []clipboard.File{{Name: "clipboard.png", Data: []byte("x")}}
	d = showOn(t, withClipboard(clipboard.Content{Files: files}, nil, nil), "macmini")
	pasteFileKey(d)
	var put proto.DropPut
	m := lastDropRequest(t, d, proto.TypeDropPut, &put)
	d.Reply(proto.ErrReply(m.ID, proto.CodeUnsupported, "pasting the clipboard as a file needs a newer devtools server"))
	if n := notice(d); n != "macmini: pasting the clipboard as a file needs a newer devtools server" {
		t.Fatalf("notice %q", n)
	}
	// it is over: the next press starts again
	pasteFileKey(d)
	if rs := d.F.Requests(); len(rs) != 2 || rs[1].T != proto.TypeDropPut {
		t.Fatalf("requests %v", rs)
	}
}

func TestOnePasteFileAtATime(t *testing.T) {
	reads := 0
	files := []clipboard.File{{Name: "clipboard.png", Data: []byte("x")}}
	d := showOn(t, withClipboard(clipboard.Content{Files: files}, nil, &reads), "macmini")
	pasteFileKey(d)
	pasteFileKey(d)
	if reads != 1 || len(d.F.Requests()) != 1 {
		t.Fatalf("%d reads and %d requests for two presses during one upload", reads, len(d.F.Requests()))
	}
	if n := notice(d); n != "Not pasted: the last paste is still being sent" {
		t.Fatalf("notice %q", n)
	}
}

func TestAnUploadEndsWhenTheViewChanges(t *testing.T) {
	files := []clipboard.File{{Name: "a", Data: make([]byte, proto.MaxDropChunk+1)}}
	d := showOn(t, withClipboard(clipboard.Content{Files: files}, nil, nil), "macmini")
	pasteFileKey(d)
	var put proto.DropPut
	m := lastDropRequest(t, d, proto.TypeDropPut, &put)
	s := snapshot("", proto.Pane{ID: "p1"})
	d.Update(shown("", s)) // another machine's session is shown now
	d.Reply(proto.OKReply(m.ID, proto.DropPutResult{Drop: "d"}))
	if n := notice(d); n != "Not pasted: the session changed" {
		t.Fatalf("notice %q", n)
	}
	if rs := d.F.Requests(); rs[len(rs)-1].T != proto.TypeDropPut || len(rs) != 1+countStateGets(rs) {
		t.Fatalf("requests after the view changed: %v", rs)
	}
}

func countStateGets(rs []proto.Msg) int {
	n := 0
	for _, r := range rs {
		if r.T == proto.TypeStateGet {
			n++
		}
	}
	return n
}

func TestTheUploadEndsWhenTheFocusLeavesItsPane(t *testing.T) {
	files := []clipboard.File{{Name: "clipboard.png", Data: []byte("x")}}
	d := clienttest.New(t, withClipboard(clipboard.Content{Files: files}, nil, nil))
	s := snapshot("right", proto.Pane{ID: "p1"}, proto.Pane{ID: "p2"})
	d.F.SetState(s)
	d.Update(online(fleet.MachineState{Name: "macmini", Host: "macmini", State: "online"}))
	d.Update(shown("macmini", s))
	d.Update(frame("p1", 1, 40, 23, true))
	d.Update(frame("p2", 1, 39, 23, true))
	pasteFileKey(d)
	var put proto.DropPut
	putMsg := lastDropRequest(t, d, proto.TypeDropPut, &put)

	// the focus moves to p2 meanwhile
	s.Tabs[0].Focused, s.Rev = "p2", 2
	d.F.SetState(s)
	d.Key("ctrl+l")
	var focus proto.PaneFocus
	d.Reply(proto.OKReply(lastDropRequest(t, d, proto.TypePaneFocus, &focus).ID, proto.PaneFocusResult{}))
	d.Reply(proto.OKReply(putMsg.ID, proto.DropPutResult{Drop: "d"}))
	if n := notice(d); n != "Not pasted: the focus moved to another pane" {
		t.Fatalf("notice %q", n)
	}
	for _, r := range d.F.Requests() {
		if r.T == proto.TypeDropPaste {
			t.Fatal("the paths were pasted after the focus moved")
		}
	}
}

func TestEveryRequestOfAnUploadIsBoundToItsView(t *testing.T) {
	files := []clipboard.File{{Name: "clipboard.png", Data: []byte("x")}}
	d := showOn(t, withClipboard(clipboard.Content{Files: files}, nil, nil), "macmini")
	pasteFileKey(d)
	var put proto.DropPut
	d.Reply(proto.OKReply(lastDropRequest(t, d, proto.TypeDropPut, &put).ID, proto.DropPutResult{Drop: "d"}))
	calls := d.F.CallsOf("RequestIn")
	if len(calls) != 2 {
		t.Fatalf("%d requests through RequestIn, want drop.put and drop.paste", len(calls))
	}
	for _, c := range calls {
		if c.Target.Machine != "macmini" || c.Target.Session != "s1" {
			t.Fatalf("%s bound to %+v", c.Msg.T, c.Target)
		}
	}

	d = showOn(t, withClipboard(clipboard.Content{Paths: []string{"/home/u/a.png"}}, nil, nil), "")
	pasteFileKey(d)
	if c := d.F.CallsOf("InputIn"); len(c) != 1 || c[0].Target.Session != "s1" {
		t.Fatalf("the paste of local paths: %v", c)
	}
}

func TestPathsThatAPasteWouldChangeAreNotPasted(t *testing.T) {
	d := showOn(t, withClipboard(clipboard.Content{Paths: []string{"/home/u/ok.png", "/home/u/bad\x1b[201~.png"}}, nil, nil), "")
	pasteFileKey(d)
	if in := d.F.Inputs(); len(in) != 0 {
		t.Fatalf("pasted %v", in)
	}
	if n := notice(d); !strings.HasPrefix(n, "Not pasted: bad") || !strings.HasSuffix(n, "has a name that cannot be pasted") {
		t.Fatalf("notice %q", n)
	}
}
