package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/aitest"
	"devtools/internal/ai/harness"
	"devtools/internal/clipboard"
	"devtools/internal/platform"
	"devtools/internal/ui"
)

// pngHead is the start of a PNG file; the view looks at names only, the
// host at the bytes.
var pngHead = []byte("\x89PNG\r\n\x1a\n")

// imageFiles writes an image file of each name into a directory of the
// test and returns their paths.
func imageFiles(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, pngHead, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}

// paste pastes text into the model, as a terminal's bracketed paste does.
func paste(t *testing.T, m *Model, text string) {
	t.Helper()
	_, cmd := m.Update(tea.PasteMsg{Content: text})
	exec(t, m, cmd)
}

// sentImages are the paths of the images of every message sent to c.
func sentImages(c *aitest.Conversation) [][]string {
	var out [][]string
	for _, call := range convCalls(c, "Send") {
		var paths []string
		for _, im := range call.Input.Images {
			paths = append(paths, im.Path)
		}
		out = append(out, paths)
	}
	return out
}

func TestAPastedImagePathBecomesAChipAndOtherTextStaysText(t *testing.T) {
	paths := imageFiles(t, "shot.png", "two words.JPG")
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)

	typeText(t, m, "compare ")
	// What prefix ] pastes: the paths, each quoted for a shell where it
	// needs it, apart by spaces.
	paste(t, m, clipboard.Paste(paths)+"\n")
	typeText(t, m, " please")
	want := "compare " + ui.AI("image-chip", "shot.png") + " " + ui.AI("image-chip", "two words.JPG") + " please"
	if got := composerText(m); got != want {
		t.Fatalf("the composer shows %q, want %q", got, want)
	}
	press(t, m, keyEnter)
	calls := convCalls(c, "Send")
	if len(calls) != 1 || calls[0].Input.Text != "compare please" || !slices.Equal(sentImages(c)[0], paths) {
		t.Fatalf("sent %+v", calls)
	}
	if calls[0].Input.Images[0].Data != nil {
		t.Fatal("the view read an image: the host reads them")
	}

	// A paste that is not only paths of image files is text, as typed:
	// a path among words, a file that is no image by its name, a file
	// that is not there, a relative path, a link to an image.
	link := filepath.Join(t.TempDir(), "link.png")
	if err := os.Symlink(paths[0], link); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(filepath.Dir(paths[0]), "notes.txt")
	os.WriteFile(notes, []byte("x"), 0o600)
	for _, text := range []string{
		"look at " + paths[0],
		notes,
		filepath.Join(filepath.Dir(paths[0]), "missing.png"),
		"shot.png",
		link,
		paths[0] + " '" + paths[1],
	} {
		m.comp.Reset()
		paste(t, m, text)
		if m.comp.chipCount() != 0 || m.comp.Text() != text {
			t.Errorf("the paste %q made %d chips and the text %q", text, m.comp.chipCount(), m.comp.Text())
		}
	}

	// A message takes at most harness.MaxImages images.
	m.comp.Reset()
	many := imageFiles(t, "1.png", "2.png", "3.png", "4.png", "5.png", "6.png")
	paste(t, m, clipboard.Paste(many))
	paste(t, m, clipboard.Paste(many))
	if n := m.comp.chipCount(); n != harness.MaxImages || !toastSays(m, ui.AI("image-limit", "8")) {
		t.Fatalf("%d chips after twelve images; toasts %+v", n, m.toasts)
	}
}

// fakeClipboard is a clipboard of a test (clipboard.Source).
type fakeClipboard struct {
	types []string
	data  map[string][]byte
	err   error
}

func (f fakeClipboard) Types(context.Context) ([]string, error) { return f.types, f.err }

func (f fakeClipboard) Read(_ context.Context, typ string, max int64) ([]byte, error) {
	d, ok := f.data[typ]
	if !ok {
		return nil, errors.New("no " + typ)
	}
	if int64(len(d)) > max {
		return nil, platform.ErrClipboardTooLarge
	}
	return d, nil
}

var keyCtrlV = tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl}

func TestCtrlVWithAnImageOnTheClipboardAddsAChip(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Codex))
	m := newModel(t, c, 80, 24, nil)
	dir := t.TempDir()
	var saved []string
	m.o.SaveImage = func(name string, data []byte) (string, error) {
		p := filepath.Join(dir, name)
		saved = append(saved, name)
		return p, os.WriteFile(p, data, 0o600)
	}
	m.o.Clipboard = fakeClipboard{
		types: []string{"text/html", "image/png", "public.utf8-plain-text"},
		data:  map[string][]byte{"image/png": pngHead},
	}

	typeText(t, m, "what is this")
	press(t, m, keyCtrlV)
	if got, want := composerText(m), "what is this"+ui.AI("image-chip", "clipboard.png"); got != want {
		t.Fatalf("the composer shows %q, want %q", got, want)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "clipboard.png")); err != nil || string(got) != string(pngHead) || !slices.Equal(saved, []string{"clipboard.png"}) {
		t.Fatalf("the image was written as %q: %q, %v", saved, got, err)
	}
	press(t, m, keyEnter)
	if got := sentImages(c); len(got) != 1 || !slices.Equal(got[0], []string{filepath.Join(dir, "clipboard.png")}) {
		t.Fatalf("sent the images %q", got)
	}

	// Copied image files become chips by their own paths; text is text.
	files := imageFiles(t, "a.png", "b.webp")
	m.o.Clipboard = fakeClipboard{types: []string{"text/uri-list"}, data: map[string][]byte{"text/uri-list": []byte("file://" + files[0] + "\nfile://" + files[1])}}
	press(t, m, keyCtrlV)
	if m.comp.chipCount() != 2 || len(saved) != 1 {
		t.Fatalf("copied images made %d chips, %d files", m.comp.chipCount(), len(saved))
	}
	m.comp.Reset()
	m.o.Clipboard = fakeClipboard{types: []string{"UTF8_STRING"}, data: map[string][]byte{"UTF8_STRING": []byte("plain words")}}
	press(t, m, keyCtrlV)
	if m.comp.Text() != "plain words" {
		t.Fatalf("text on the clipboard became %q", m.comp.Text())
	}

	// Content the harnesses cannot take, an empty or failing clipboard and
	// no clipboard at all are notices.
	m.comp.Reset()
	for _, cb := range []struct {
		src  clipboard.Source
		says string
	}{
		{fakeClipboard{types: []string{"application/pdf"}, data: map[string][]byte{"application/pdf": []byte("%PDF")}}, ui.AI("clipboard-no-image")},
		{fakeClipboard{types: []string{"image/png"}, data: map[string][]byte{"image/png": make([]byte, harness.MaxImageBytes+1)}}, ui.AI("image-too-large", "20")},
		{fakeClipboard{}, ui.AI("clipboard-empty")},
		{fakeClipboard{err: errors.New("osascript: timed out")}, ui.AI("clipboard-failed", "osascript: timed out")},
		{nil, ui.AI("no-clipboard")},
	} {
		m.o.Clipboard = cb.src
		press(t, m, keyCtrlV)
		if !toastSays(m, cb.says) || !m.comp.Empty() {
			t.Errorf("want the notice %q; toasts %+v, composer %q", cb.says, m.toasts, m.comp.Text())
		}
	}
}

func TestBackspaceRemovesAWholeChip(t *testing.T) {
	paths := imageFiles(t, "shot.png")
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "ab")
	paste(t, m, paths[0])
	typeText(t, m, "c")
	press(t, m, keyLeft) // before c, after the chip
	if x, y := m.comp.cursor(m.composerWidth()); y != 0 || x != 2+textCells(ui.AI("image-chip", "shot.png")) {
		t.Fatalf("the cursor is at %d,%d; want it past the chip's label", x, y)
	}
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if m.comp.Text() != "abc" || m.comp.chipCount() != 0 || composerText(m) != "abc" {
		t.Fatalf("after one backspace the composer holds %q, shows %q", m.comp.Text(), composerText(m))
	}
	press(t, m, keyEnter)
	if calls := convCalls(c, "Send"); len(calls) != 1 || calls[0].Input.Text != "abc" || len(calls[0].Input.Images) != 0 {
		t.Fatalf("sent %+v", calls)
	}

	// A chip's rune that comes as text, typed or pasted, is no chip.
	paste(t, m, "x"+string(chipFirst)+"y")
	if m.comp.Text() != "xy" {
		t.Fatalf("a pasted chip rune stayed: %q", m.comp.Text())
	}
}

func TestShellWordsTakesWhatAPasteOfPathsHolds(t *testing.T) {
	for in, want := range map[string][]string{
		"/a/b.png":                        {"/a/b.png"},
		"/a/b.png /c/d.png":               {"/a/b.png", "/c/d.png"},
		`'/a/it'\''s here.png'`:           {"/a/it's here.png"},
		`/a/two\ words.png`:               {"/a/two words.png"},
		`"/a/\"q\" $x.png"`:               {`/a/"q" $x.png`},
		"  /a.png\n/b.png  ":              {"/a.png", "/b.png"},
		"''":                              {""},
		strings.Repeat(" ", 3):            nil,
		clipboard.Paste([]string{"/x y"}): {"/x y"},
	} {
		got, ok := shellWords(in)
		if !ok || !slices.Equal(got, want) {
			t.Errorf("shellWords(%q) = %q, %t; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"'/a.png", `"/a.png`, `/a.png\`} {
		if _, ok := shellWords(bad); ok {
			t.Errorf("shellWords(%q) took it", bad)
		}
	}
}

func TestAPasteOfMoreImagesThanAMessageTakesAttachesWhatItCanAndSaysSo(t *testing.T) {
	nine := imageFiles(t, "1.png", "2.png", "3.png", "4.png", "5.png", "6.png", "7.png", "8.png", "9.png")
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	// Nine at once, as nine in two pastes do: eight chips and the notice,
	// not nine paths as text.
	paste(t, m, clipboard.Paste(nine))
	if n := m.comp.chipCount(); n != harness.MaxImages || strings.Contains(m.comp.Text(), "/") || !toastSays(m, ui.AI("image-limit", "8")) {
		t.Fatalf("a paste of nine images made %d chips, the text %q; toasts %+v", n, m.comp.Text(), m.toasts)
	}
	press(t, m, keyEnter)
	if got := sentImages(c); len(got) != 1 || !slices.Equal(got[0], nine[:harness.MaxImages]) {
		t.Fatalf("sent the images %q", got)
	}

	// So do nine image files copied to the clipboard.
	m.toasts = nil
	var uris []string
	for _, p := range nine {
		uris = append(uris, "file://"+p)
	}
	m.o.Clipboard = fakeClipboard{types: []string{"text/uri-list"}, data: map[string][]byte{"text/uri-list": []byte(strings.Join(uris, "\n"))}}
	press(t, m, keyCtrlV)
	if n := m.comp.chipCount(); n != harness.MaxImages || strings.Contains(m.comp.Text(), "/") || !toastSays(m, ui.AI("image-limit", "8")) {
		t.Fatalf("ctrl+v of nine images made %d chips, the text %q; toasts %+v", n, m.comp.Text(), m.toasts)
	}
}

func TestEnterAfterASlashWordAndAChipSendsTheImage(t *testing.T) {
	paths := imageFiles(t, "shot.png")
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	typeText(t, m, "/review")
	if m.pal == nil {
		t.Fatal("a slash and a word did not open the palette")
	}
	// The chip's rune is no space, but no filter of the palette either: a
	// chip closes it, and enter sends the message with its image.
	paste(t, m, paths[0])
	if m.pal != nil {
		t.Fatal("the palette stayed open over a chip")
	}
	press(t, m, keyEnter)
	calls := convCalls(c, "Send")
	if len(calls) != 1 || calls[0].Input.Text != "/review" || !slices.Equal(sentImages(c)[0], paths) || strings.ContainsFunc(calls[0].Input.Text, isChip) {
		t.Fatalf("sent %+v", calls)
	}
}

func TestAcceptingACompletionNeverBringsBackARemovedChip(t *testing.T) {
	paths := imageFiles(t, "shot.png")
	c, m := paletteModel(t, harness.Claude, nil)
	paste(t, m, paths[0])
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	if m.comp.Text() != "" {
		t.Fatalf("backspace left %q", m.comp.Text())
	}
	// A file whose name holds the rune the removed chip stood for.
	named := "a" + string(chipFirst) + ".txt"
	c.SetComplete(prefixCompletions(named))
	typeText(t, m, "@a")
	if !m.menuOpen() {
		t.Fatal("no completion for @a")
	}
	press(t, m, keyTab)
	if m.comp.chipCount() != 0 || strings.ContainsFunc(m.comp.Text(), isChip) {
		t.Fatalf("the completion made a chip: %q", m.comp.Text())
	}
	press(t, m, keyEnter)
	calls := convCalls(c, "Send")
	if len(calls) != 1 || len(calls[0].Input.Images) != 0 || calls[0].Input.Text != "@a.txt " {
		t.Fatalf("sent %+v", calls)
	}
	// The records of chips an edit took are not kept.
	paste(t, m, paths[0])
	press(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	paste(t, m, paths[0])
	if len(m.comp.chips) != 1 {
		t.Fatalf("%d chip records for one chip", len(m.comp.chips))
	}
}

func TestAClipboardReadThatEndsAfterItsDraftWasSentAttachesNothing(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	dir := t.TempDir()
	m.o.SaveImage = func(name string, data []byte) (string, error) {
		p := filepath.Join(dir, name)
		return p, os.WriteFile(p, data, 0o600)
	}
	m.o.Clipboard = fakeClipboard{types: []string{"image/png"}, data: map[string][]byte{"image/png": pngHead}}
	typeText(t, m, "first")
	// ctrl+v; the read is slow, and the draft is sent before it ends.
	_, read := m.Update(keyCtrlV)
	if read == nil {
		t.Fatal("ctrl+v read nothing")
	}
	press(t, m, keyEnter)
	typeText(t, m, "second")
	exec(t, m, read)
	if m.comp.chipCount() != 0 || m.comp.Text() != "second" {
		t.Fatalf("the image of the sent draft went into the next: %q, %d chips", m.comp.Text(), m.comp.chipCount())
	}
	// So does a draft cleared with ctrl+c.
	_, read = m.Update(keyCtrlV)
	press(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	exec(t, m, read)
	if m.comp.chipCount() != 0 || !m.comp.Empty() {
		t.Fatalf("the image of a cleared draft came back: %q", m.comp.Text())
	}
	// A read that ends in its own draft attaches.
	_, read = m.Update(keyCtrlV)
	exec(t, m, read)
	if m.comp.chipCount() != 1 {
		t.Fatalf("ctrl+v made %d chips", m.comp.chipCount())
	}
	press(t, m, keyEnter)
	if got := sentImages(c); len(got) != 2 || len(got[0]) != 0 || len(got[1]) != 1 {
		t.Fatalf("sent the images %q", got)
	}
}

func TestAPasteOfPathsOnAFileSystemThatDoesNotAnswerIsText(t *testing.T) {
	c := aitest.NewConversation(fakeState(harness.Claude))
	m := newModel(t, c, 80, 24, nil)
	hung := make(chan struct{})
	defer close(hung)
	lstat = func(string) (os.FileInfo, error) {
		<-hung
		return nil, os.ErrNotExist
	}
	defer func() { lstat = os.Lstat }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		paste(t, m, "/net/mount/shot.png")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the paste held the view")
	}
	if m.comp.chipCount() != 0 || m.comp.Text() != "/net/mount/shot.png" {
		t.Fatalf("the paste made %q, %d chips", m.comp.Text(), m.comp.chipCount())
	}
}

func TestTheComposerWrapsAtWordsAndKeepsTheCursorOnItsLine(t *testing.T) {
	// An area 11 cells wide takes 10 of text: the cursor after a full line
	// keeps the last cell.
	const area = 11
	type cur struct{ at, row, col int }
	for _, tc := range []struct {
		name, s string
		secret  bool
		lines   []string
		curs    []cur
	}{
		{name: "words", s: "hello world again", lines: []string{"hello ", "world ", "again"},
			curs: []cur{{6, 1, 0}, {5, 0, 5}, {17, 2, 5}}},
		{name: "a space past the end hangs", s: "abcdefghij klm", lines: []string{"abcdefghij ", "klm"},
			curs: []cur{{10, 0, 10}, {11, 1, 0}}},
		{name: "a hanging space at the end leaves a line for the cursor", s: "abcdefghij ", lines: []string{"abcdefghij ", ""},
			curs: []cur{{10, 0, 10}, {11, 1, 0}}},
		{name: "spaces hang together", s: "abcdefgh    x", lines: []string{"abcdefgh    ", "x"},
			curs: []cur{{11, 0, 10}, {12, 1, 0}}},
		{name: "a word wider than the line", s: "a verylongwordhere", lines: []string{"a ", "verylongwo", "rdhere"}},
		{name: "indentation is no break", s: "            ab", lines: []string{"          ", "  ab"}},
		{name: "newlines", s: "one two\nthree four five", lines: []string{"one two", "three four ", "five"}},
		{name: "a secret breaks between clusters", s: "ab cd ef gh ij", secret: true, lines: []string{"ab cd ef g", "h ij"}},
		{name: "a space with a mark on it does not hang", s: "abcdefghij \u0301x", lines: []string{"abcdefghij", " \u0301x"}},
		{name: "what follows hanging spaces starts the next line", s: "abcdefghij \u200bx", lines: []string{"abcdefghij ", "\u200bx"},
			curs: []cur{{11, 1, 0}}},
	} {
		c := &composer{s: tc.s, secret: tc.secret, want: -1}
		var got []string
		for _, l := range c.layout(area) {
			got = append(got, tc.s[l.start:l.end])
			if l.w > area-1 {
				t.Errorf("%s: line %q takes %d cells", tc.name, tc.s[l.start:l.end], l.w)
			}
		}
		if !slices.Equal(got, tc.lines) {
			t.Errorf("%s: lines %q, want %q", tc.name, got, tc.lines)
		}
		for _, k := range tc.curs {
			c.cur = k.at
			if x, y := c.cursor(area); x != k.col || y != k.row {
				t.Errorf("%s: the cursor at %d is at %d,%d, want %d,%d", tc.name, k.at, x, y, k.col, k.row)
			}
		}
	}

	// Up and down keep the column, and never land on the end of a line
	// the next continues, which is the next one's start.
	c := &composer{s: "hello world again", want: -1}
	c.cur = len(c.s)
	if !c.Up(area) || c.cur != 11 {
		t.Fatalf("up from the end went to %d, want 11", c.cur)
	}
	if !c.Up(area) || c.cur != 5 {
		t.Fatalf("up again went to %d, want 5", c.cur)
	}
	c = &composer{s: "abcdefghijklmnopqrst", want: -1}
	c.cur = len(c.s)
	if !c.Up(area) || c.cur != 9 {
		t.Fatalf("up from the end of a full last line went to %d, want 9", c.cur)
	}
	if x, y := c.cursor(area); x != 9 || y != 0 {
		t.Fatalf("the cursor is at %d,%d, want 9,0", x, y)
	}
	if !c.Down(area) || c.cur != 20 {
		t.Fatalf("down went to %d, want back to the end, 20", c.cur)
	}
	// The line after spaces hanging at the end is the cursor's alone: down
	// does not go there.
	c = &composer{s: "top\nabcdefghij ", want: -1}
	if !c.Down(area) || c.cur != 4 {
		t.Fatalf("down from the top went to %d, want 4", c.cur)
	}
	if c.Down(area) || c.cur != 4 {
		t.Fatalf("down onto the cursor's line went to %d", c.cur)
	}

	// Replace keeps the draft, so a paste on its way still comes.
	c = &composer{s: "/dep", cur: 2, want: -1}
	draft := c.draft
	c.Replace("/deploy ")
	if c.s != "/deploy " || c.cur != len(c.s) || c.draft != draft {
		t.Fatalf("replace left %q, the cursor at %d, draft %d (was %d)", c.s, c.cur, c.draft, draft)
	}
}
