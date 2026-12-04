package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/testkit"
)

// dropServer is a test server with a paste directory, a session shown on
// an interactive client and the pane of that session.
func dropServer(t *testing.T) (ts *testServer, a *prototest.Client, pane *fakePane, paneID, base string) {
	t.Helper()
	base = filepath.Join(testkit.ShortTempDir(t), "run", "paste")
	ts = newTestServer(t, func(o *Options) { o.PasteDir = base })
	c := ts.oneshot()
	s, _, p := ts.open(c)
	a = ts.interactive()
	ts.view(a, s, 80, 24)
	return ts, a, ts.pane(p), p, base
}

func put(t *testing.T, c *prototest.Client, q proto.DropPut) string {
	t.Helper()
	var res proto.DropPutResult
	ok(t, c, q).Msg.Decode(&res)
	if !isDropID(res.Drop) {
		t.Fatalf("drop.put answered the drop %q", res.Drop)
	}
	return res.Drop
}

func refusedWith(t *testing.T, c *prototest.Client, q proto.Typed, code string) string {
	t.Helper()
	r := c.Request(q)
	if r.OK || r.Code != code {
		t.Fatalf("%s answered ok=%t %s %q, want %s", q.Type(), r.OK, r.Code, r.Text, code)
	}
	return r.Text
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestADropIsWrittenPrivatelyAndItsPathsArePasted(t *testing.T) {
	ts, a, f, p, base := dropServer(t)
	if !slices.Contains(a.Welcome().Caps, proto.CapDrop) {
		t.Fatalf("welcome.caps %v lacks drop", a.Welcome().Caps)
	}
	png := []byte("\x89PNG\r\n\x1a\nthe first chunk")
	id := put(t, a, proto.DropPut{Name: "clipboard.png", Data: png[:8]})
	put(t, a, proto.DropPut{Drop: id, Name: "clipboard.png", Append: true, Data: png[8:]})
	put(t, a, proto.DropPut{Drop: id, Name: "it's a note.txt", Data: []byte("hello")})
	var res proto.DropPasteResult
	ok(t, a, proto.DropPaste{Drop: id, Pane: p}).Msg.Decode(&res)

	dir := filepath.Join(base, id)
	want := []string{filepath.Join(dir, "clipboard.png"), filepath.Join(dir, "it's a note.txt")}
	if !slices.Equal(res.Paths, want) {
		t.Fatalf("paths %q, want %q", res.Paths, want)
	}
	if got, _ := os.ReadFile(want[0]); !bytes.Equal(got, png) {
		t.Fatalf("the image holds %q", got)
	}
	if got, _ := os.ReadFile(want[1]); string(got) != "hello" {
		t.Fatalf("the note holds %q", got)
	}
	for path, m := range map[string]os.FileMode{base: 0o700, dir: 0o700, want[0]: 0o600, want[1]: 0o600} {
		if got := mode(t, path); got != m {
			t.Errorf("%s has mode %o, want %o", path, got, m)
		}
	}
	text := want[0] + " '" + dir + "/it'\\''s a note.txt'"
	paste := fmt.Sprintf("paste %q first=true last=true", text)
	testkit.Eventually(t, 5*time.Second, "the paths reach the pane", func() bool { return f.hasInput(paste) })

	// pasted, the drop takes no more data and stays
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "more.txt", Data: []byte("x")}, proto.CodeInvalid)
	refusedWith(t, a, proto.DropPaste{Drop: id, Pane: p}, proto.CodeInvalid)
	a.Close()
	ts.sync(ts.oneshot())
	if _, err := os.Stat(want[0]); err != nil {
		t.Fatalf("a pasted drop went with its connection: %v", err)
	}
}

func TestADropThatIsNotPastedIsRemoved(t *testing.T) {
	ts, a, _, p, base := dropServer(t)
	first := put(t, a, proto.DropPut{Name: "a.txt", Data: []byte("a")})
	second := put(t, a, proto.DropPut{Name: "b.txt", Data: []byte("b")})
	if first == second {
		t.Fatal("a new drop has the name of the old one")
	}
	if _, err := os.Stat(filepath.Join(base, first)); !os.IsNotExist(err) {
		t.Fatalf("the drop that a new one replaced is still there: %v", err)
	}
	refusedWith(t, a, proto.DropPaste{Drop: first, Pane: p}, proto.CodeInvalid)

	// a refusal lets go of the drop
	refusedWith(t, a, proto.DropPut{Drop: second, Name: "../escape", Data: []byte("x")}, proto.CodeInvalid)
	if _, err := os.Stat(filepath.Join(base, second)); !os.IsNotExist(err) {
		t.Fatalf("the refused drop is still there: %v", err)
	}

	// the end of the connection lets go of the drop it did not paste
	third := put(t, a, proto.DropPut{Name: "c.txt", Data: []byte("c")})
	a.Close()
	testkit.Eventually(t, 5*time.Second, "the drop of the closed connection is removed", func() bool {
		_, err := os.Stat(filepath.Join(base, third))
		return os.IsNotExist(err)
	})
	ts.sync(ts.oneshot())
}

func TestDropRefusals(t *testing.T) {
	ts, a, f, _, _ := dropServer(t)
	for _, name := range []string{"", ".", "..", "a/b", "/abs", "bell\a.txt", "esc\x1b[201~.txt", "nl\n.txt", "c1\u009b.txt", "ls\u2028.txt", strings.Repeat("n", 256)} {
		refusedWith(t, a, proto.DropPut{Name: name, Data: []byte("x")}, proto.CodeInvalid)
	}
	refusedWith(t, a, proto.DropPut{Name: "big", Data: make([]byte, proto.MaxDropChunk+1)}, proto.CodeLimit)
	refusedWith(t, a, proto.DropPut{Drop: "0123456789abcdef", Name: "a", Data: []byte("x")}, proto.CodeInvalid)

	id := put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "b", Append: true, Data: []byte("x")}, proto.CodeInvalid)
	id = put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "a", Data: []byte("x")}, proto.CodeInvalid)

	// at most MaxDropFiles files
	id = put(t, a, proto.DropPut{Name: "f0", Data: nil})
	for i := 1; i < proto.MaxDropFiles; i++ {
		put(t, a, proto.DropPut{Drop: id, Name: fmt.Sprint("f", i)})
	}
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "one-too-many"}, proto.CodeLimit)

	// at most MaxDrop bytes
	chunk := make([]byte, proto.MaxDropChunk)
	id = put(t, a, proto.DropPut{Name: "big", Data: chunk})
	for n := proto.MaxDropChunk; n < proto.MaxDrop; n += proto.MaxDropChunk {
		put(t, a, proto.DropPut{Drop: id, Name: "big", Append: true, Data: chunk})
	}
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "big", Append: true, Data: []byte("x")}, proto.CodeLimit)

	// only into a pane shown on the connection, only on an interactive one
	id = put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	refusedWith(t, a, proto.DropPaste{Drop: id, Pane: "p999"}, proto.CodeNoPane)
	c := ts.oneshot()
	refusedWith(t, c, proto.DropPut{Name: "a", Data: []byte("x")}, proto.CodeInvalid)

	ts.sync(a)
	for _, in := range f.inputLog() {
		if strings.HasPrefix(in, "paste") {
			t.Fatalf("a refused drop reached the pane: %s", in)
		}
	}
}

func TestWithoutAPasteDirectoryThereAreNoDrops(t *testing.T) {
	ts := newTestServer(t)
	a := ts.interactive()
	if slices.Contains(a.Welcome().Caps, proto.CapDrop) {
		t.Fatal("a server without a paste directory claims drop")
	}
	refusedWith(t, a, proto.DropPut{Name: "a", Data: []byte("x")}, proto.CodeUnsupported)
}

func TestPruneRemovesOnlyOldDrops(t *testing.T) {
	base := t.TempDir()
	old, fresh, other := "00112233445566aa", "00112233445566bb", "not-a-drop"
	for _, n := range []string{old, fresh, other} {
		mkdir(t, filepath.Join(base, n))
	}
	long := time.Now().Add(-DropLife - time.Minute)
	for _, n := range []string{old, other} {
		if err := os.Chtimes(filepath.Join(base, n), long, long); err != nil {
			t.Fatal(err)
		}
	}
	pruneDrops(base, time.Now().Add(-DropLife), dropStore)
	for n, want := range map[string]bool{old: false, fresh: true, other: true} {
		_, err := os.Stat(filepath.Join(base, n))
		if (err == nil) != want {
			t.Errorf("%s: exists %t, want %t", n, err == nil, want)
		}
	}
}

func TestPruneKeepsTheStoreUnderItsBoundAndNeverFollowsALink(t *testing.T) {
	base := mkdir(t, filepath.Join(t.TempDir(), "paste"))
	now := time.Now()
	ids := []string{"00000000000000a1", "00000000000000a2", "00000000000000a3"}
	for i, id := range ids {
		dir := mkdir(t, filepath.Join(base, id))
		if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}
		at := now.Add(time.Duration(i-3) * time.Minute) // a1 oldest
		os.Chtimes(dir, at, at)
	}
	pruneDrops(base, now.Add(-DropLife), 250)
	for i, id := range ids {
		_, err := os.Stat(filepath.Join(base, id))
		if (err == nil) != (i > 0) {
			t.Errorf("%s: exists %t; want only the oldest gone", id, err == nil)
		}
	}

	// a paste directory that is a link to another one is not swept
	other := mkdir(t, filepath.Join(t.TempDir(), "other"))
	victim := mkdir(t, filepath.Join(other, "00000000000000b1"))
	long := now.Add(-DropLife - time.Hour)
	os.Chtimes(victim, long, long)
	link := filepath.Join(t.TempDir(), "paste")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	pruneDrops(link, now.Add(-DropLife), 0)
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("the sweep followed the link: %v", err)
	}
}

func TestARefusedPasteIsLetGoOf(t *testing.T) {
	_, a, f, p, base := dropServer(t)
	exists := func(id string) bool { _, err := os.Stat(filepath.Join(base, id)); return err == nil }

	id := put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	refusedWith(t, a, proto.DropPaste{Drop: id, Pane: "p999"}, proto.CodeNoPane)
	if exists(id) {
		t.Fatal("the drop of a refused paste stays")
	}
	id = put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	r := a.Request(proto.DropPut{Drop: id, Name: "a", Append: true, Data: []byte("y")})
	if !r.OK {
		t.Fatalf("append: %s", r.Text)
	}
	a.Request(proto.PaneText{}) // anything the reader reads
	if !exists(id) {
		t.Fatal("a drop in use went")
	}

	// a pane whose program ended takes no paste: an error, and the drop goes
	id = put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	f.exit(0, "")
	f.closeInput()
	refusedWith(t, a, proto.DropPaste{Drop: id, Pane: p}, proto.CodeNoPane)
	if exists(id) {
		t.Fatal("the drop of a paste the pane did not take stays")
	}
}

func TestADropIsWrittenOnlyUnderPrivateDirectories(t *testing.T) {
	tmp := t.TempDir()
	shared := mkdir(t, filepath.Join(tmp, "shared"))
	if err := os.Symlink(shared, filepath.Join(tmp, "paste")); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, func(o *Options) { o.PasteDir = filepath.Join(tmp, "paste") })
	a := ts.interactive()
	refusedWith(t, a, proto.DropPut{Name: "a", Data: []byte("x")}, proto.CodeInternal)
	if es, _ := os.ReadDir(shared); len(es) != 0 {
		t.Fatalf("a drop went through the link: %v", es)
	}
}

func TestADropLeftAloneIsLetGoOf(t *testing.T) {
	base := filepath.Join(testkit.ShortTempDir(t), "paste")
	ts := newTestServer(t, func(o *Options) { o.PasteDir, o.DropIdle = base, 50*time.Millisecond })
	a := ts.interactive()
	id := put(t, a, proto.DropPut{Name: "a", Data: []byte("x")})
	time.Sleep(100 * time.Millisecond)
	ts.sync(a) // the reader reads a message
	if _, err := os.Stat(filepath.Join(base, id)); !os.IsNotExist(err) {
		t.Fatalf("an idle drop stays: %v", err)
	}
	refusedWith(t, a, proto.DropPut{Drop: id, Name: "a", Append: true, Data: []byte("y")}, proto.CodeInvalid)
}
