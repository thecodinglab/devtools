package client_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"devtools/internal/client"
	"devtools/internal/client/chrome"
	"devtools/internal/client/clienttest"
	"devtools/internal/fleet"
	"devtools/internal/graphics"
	"devtools/internal/proto"
	"devtools/internal/screen"
	"devtools/internal/testkit/golden"
)

// The cells of kitty's Unicode placeholders as a program writes them:
// U+10EEEE, then the diacritics of the row, the column and the high byte
// of the image id (0, 1 and 2 are the first three of kitty's table).
const (
	ph = "\U0010EEEE"
	d0 = "\u0305"
	d1 = "\u030D"
	d2 = "\u030E"
)

// image1 is the foreground of a placeholder of image 1: colour 1 of 256.
const image1 = "\x1b[0;38;5;1m"

// imageRows are two rows of a placeholder area of image 1, 3 cells wide:
// the first row names every cell, the second only its row.
var imageRows = []string{
	image1 + ph + d0 + d0 + ph + d0 + d1 + ph + d0 + d2 + "\x1b[0m x",
	image1 + ph + d1 + ph + d1 + ph + d1 + "\x1b[0m y",
}

// showImages is a driver of a 26 by 6 window with graphics on in 24-bit
// colour, showing p1 (12 columns) and p2 (13 columns) side by side, 5 rows
// each, with the rows given.
func showImages(t *testing.T, graphicsOn bool, p1, p2 []string) *clienttest.Driver {
	t.Helper()
	d := clienttest.New(t, client.Options{Graphics: graphicsOn})
	d.Send(tea.WindowSizeMsg{Width: 26, Height: 6})
	d.Send(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	s := snapshot(proto.SplitRight, proto.Pane{ID: "p1", Program: "zsh"}, proto.Pane{ID: "p2", Program: "zsh"})
	d.F.SetState(s)
	d.Update(online())
	d.Update(shown("", s))
	d.Update(frame("p1", 1, 12, 5, true, p1...))
	d.Update(frame("p2", 1, 13, 5, true, p2...))
	return d
}

// put is the image.put of pane's image id of gen, whole in chunks of at
// most chunk bytes, in format 100 (the bytes need not be a PNG: nothing
// here decodes them).
func put(pane string, id uint32, gen uint64, data []byte, chunk int) []fleet.Update {
	var out []fleet.Update
	for off := 0; off < len(data); off += chunk {
		end := min(off+chunk, len(data))
		q := proto.ImagePut{Pane: pane, ID: id, Gen: gen, Format: proto.ImagePNG, Size: len(data),
			Off: off, Data: data[off:end], More: end < len(data)}
		out = append(out, fleet.Update{Kind: fleet.Image, Frame: proto.Encode(q)})
	}
	return out
}

// place is the image.place of pane's image id over cols by rows cells.
func place(pane string, id uint32, cols, rows int) fleet.Update {
	q := proto.ImagePlace{Pane: pane, ID: id, Placements: []proto.ImagePlacement{{Cols: cols, Rows: rows}}}
	return fleet.Update{Kind: fleet.Image, Frame: proto.Encode(q)}
}

// del is the image.del of pane's image id.
func del(pane string, id uint32) fleet.Update {
	return fleet.Update{Kind: fleet.Image, Frame: proto.Encode(proto.ImageDel{Pane: pane, ID: id})}
}

// updateAll applies the updates one by one.
func updateAll(d *clienttest.Driver, us []fleet.Update) {
	for _, u := range us {
		d.Update(u)
	}
}

// escapes are the kitty graphics escapes the model wrote past the
// renderer, in order, each whole from ESC _ G to ST.
func escapes(t *testing.T, d *clienttest.Driver) []string {
	t.Helper()
	var out []string
	for _, r := range d.Raw() {
		for r != "" {
			if !strings.HasPrefix(r, "\x1b_G") {
				break
			}
			end := strings.Index(r, "\x1b\\")
			if end < 0 {
				t.Fatalf("an escape without its end: %q", r)
			}
			out = append(out, r[:end+2])
			r = r[end+2:]
		}
	}
	return out
}

// commands are the escapes of the model parsed.
func commands(t *testing.T, d *clienttest.Driver) []graphics.Command {
	t.Helper()
	var out []graphics.Command
	for _, e := range escapes(t, d) {
		c, err := graphics.Parse([]byte(strings.TrimSuffix(strings.TrimPrefix(e, "\x1b_"), "\x1b\\")))
		if err != nil {
			t.Fatalf("escape %q: %v", e, err)
		}
		out = append(out, c)
	}
	return out
}

// actions is every command as its action and id, "t256", "p256", "d256"
// (a=d with d=I) or "i256" (a=d with d=i), and "+" for a chunk after the
// first of a transmit.
func actions(t *testing.T, d *clienttest.Driver) []string {
	t.Helper()
	var out []string
	for _, c := range commands(t, d) {
		switch {
		case c.Action == graphics.ActionTransmit && c.ID == 0:
			out = append(out, "+")
		case c.Action == graphics.ActionDelete:
			out = append(out, string(c.Delete)+strconv.FormatUint(uint64(c.ID), 10))
		default:
			out = append(out, string(c.Action)+strconv.FormatUint(uint64(c.ID), 10))
		}
	}
	return out
}

// transmitted is the data of every whole transmit, by the id it went out
// under.
func transmitted(t *testing.T, d *clienttest.Driver) map[uint32][][]byte {
	t.Helper()
	out := map[uint32][][]byte{}
	var id uint32
	var data []byte
	for _, c := range commands(t, d) {
		if c.Action != graphics.ActionTransmit {
			continue
		}
		if c.ID != 0 {
			id, data = c.ID, nil
		}
		data = append(data, c.Payload...)
		if !c.More {
			out[id] = append(out[id], data)
		}
	}
	return out
}

// fgAt is the foreground of the canvas cell x, y as an id: its 24 bits
// when it is a 24-bit colour, else 0.
func fgAt(d *clienttest.Driver, x, y int) uint32 {
	c := client.CanvasOf(d.M).At(x, y)
	if c.Style.Fg.Kind != 3 {
		return 0
	}
	return c.Style.Fg.V
}

// assertGolden compares got with testdata/<name>.golden; -update writes
// it.
func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if golden.Updating() {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (go test ./internal/client -update writes it); got:\n%s", name, err, got)
	}
	if msg, ok := golden.Diff(string(want), got); !ok {
		t.Errorf("golden %s: %s", name, msg)
	}
}

func TestTwoPanesWithTheSameImageIdGetDifferentIdsOutside(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	one, two := []byte("the image of p1"), []byte("the image of p2")
	updateAll(d, put("p1", 1, 1, one, 1<<20))
	updateAll(d, put("p2", 1, 1, two, 1<<20))
	d.Update(place("p1", 1, 3, 2))
	d.Update(place("p2", 1, 3, 2))
	d.Screen()
	// p1 lies at columns 0 to 11, p2 at 13 to 25
	id1, id2 := fgAt(d, 0, 0), fgAt(d, 13, 0)
	if id1 == 0 || id2 == 0 || id1 == id2 {
		t.Fatalf("the cells of p1 name image %#x and those of p2 %#x outside, want two different ids", id1, id2)
	}
	if id1 < 0x100 || id2 < 0x100 || id1 > 0xffffff || id2 > 0xffffff {
		t.Errorf("ids %#x and %#x, want them from 0x100 on and within 24 bits", id1, id2)
	}
	for x := range 3 {
		for y := range 2 {
			if got := fgAt(d, x, y); got != id1 {
				t.Errorf("p1 cell %d,%d names %#x, want %#x", x, y, got, id1)
			}
			if got := fgAt(d, 13+x, y); got != id2 {
				t.Errorf("p2 cell %d,%d names %#x, want %#x", x, y, got, id2)
			}
		}
	}
	got := transmitted(t, d)
	if len(got[id1]) != 1 || !bytes.Equal(got[id1][0], one) {
		t.Errorf("transmitted under %#x: %q, want the image of p1 once", id1, got[id1])
	}
	if len(got[id2]) != 1 || !bytes.Equal(got[id2][0], two) {
		t.Errorf("transmitted under %#x: %q, want the image of p2 once", id2, got[id2])
	}
	placed := map[uint32]bool{}
	for _, c := range commands(t, d) {
		if c.Action == graphics.ActionPlace {
			if !c.Virtual || c.Cols != 3 || c.Rows != 2 {
				t.Errorf("placement %+v, want a virtual one of 3 by 2 cells", c)
			}
			placed[c.ID] = true
		}
	}
	if !placed[id1] || !placed[id2] || len(placed) != 2 {
		t.Errorf("placements of %v, want of %#x and %#x", placed, id1, id2)
	}
}

func TestPlaceholderCellsWithOmittedDiacriticsAreMadeExplicit(t *testing.T) {
	// p1 names every cell of its first row and only the row of its
	// second; p2 names nothing, a third diacritic and a lone row
	p2 := []string{
		image1 + ph + ph + ph + d0 + d2 + d0 + "\x1b[0m",
		image1 + ph + d1 + d1 + ph + "\x1b[0m",
	}
	d := showImages(t, true, imageRows, p2)
	assertGolden(t, "images-two-panes", d.Screen().Styled())
}

func TestPlaceholderCellsAreDrawnBlankWithoutGraphics(t *testing.T) {
	rows := []string{
		"\x1b[0;38;5;1;48;5;4m" + ph + d0 + d0 + ph + d0 + d1 + "\x1b[0m a",
		image1 + ph + d1 + "\x1b[0m b",
	}
	d := showImages(t, false, rows, rows)
	sc := d.Screen()
	assertGolden(t, "images-blank", sc.Styled())
	if strings.Contains(strings.Join(sc.Lines, ""), ph) {
		t.Error("a placeholder reached the screen without graphics")
	}
	if raw := d.Raw(); len(raw) != 0 {
		t.Errorf("raw %q, want nothing without graphics", raw)
	}
}

func TestAnImageIsTransmittedOnceItsLastChunkArrivesInChunksOf4096Base64Bytes(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	data := bytes.Repeat([]byte("0123456789"), 700) // 7000 bytes, 9336 of base64
	chunks := put("p1", 1, 1, data, 4000)
	d.Update(chunks[0])
	if raw := d.Raw(); len(raw) != 0 {
		t.Fatalf("raw %q after the first chunk, want nothing before the last", raw)
	}
	d.Update(chunks[1])
	es := escapes(t, d)
	if len(es) != 3 {
		t.Fatalf("%d escapes, want a transmit in three chunks: %q", len(es), es)
	}
	payload := base64.StdEncoding.EncodeToString(data)
	for i, e := range es {
		keys, p, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(e, "\x1b_G"), "\x1b\\"), ";")
		want := payload[min(i*4096, len(payload)):min((i+1)*4096, len(payload))]
		if p != want {
			t.Errorf("chunk %d carries %d bytes of base64, want %d", i, len(p), len(want))
		}
		if !strings.Contains(keys, "q=2") {
			t.Errorf("chunk %d %q is not quiet", i, keys)
		}
		more := i < len(es)-1
		if strings.Contains(keys, "m=1") != more || strings.Contains(keys, "m=0") == more {
			t.Errorf("chunk %d keys %q, want m=%v", i, keys, map[bool]int{true: 1, false: 0}[more])
		}
	}
	if !strings.HasPrefix(es[0], "\x1b_Ga=t,f=100,i=256,") {
		t.Errorf("first chunk %q, want a transmit of format 100 under 256", es[0][:min(40, len(es[0]))])
	}
}

func TestACompressedPNGIsTransmittedWithItsSizeOnceInflated(t *testing.T) {
	// Kitty inflates exactly S bytes of a compressed PNG (100 KiB when S
	// is absent), so the transmit states the size the program gave.
	d := showImages(t, true, imageRows, nil)
	data := []byte{0x78, 0x9c, 0x63, 0x60}
	q := proto.ImagePut{Pane: "p1", ID: 1, Gen: 1, Format: proto.ImagePNG, Compressed: true, PNGSize: 5321,
		Size: len(data), Data: data}
	d.Update(fleet.Update{Kind: fleet.Image, Frame: proto.Encode(q)})
	es := escapes(t, d)
	if len(es) == 0 || !strings.HasPrefix(es[0], "\x1b_Ga=t,f=100,o=z,S=5321,i=256,") {
		t.Fatalf("escapes %q, want a transmit of a compressed PNG stating S=5321", es)
	}
}

func TestARePutOfTheSameGenIsNotTransmittedAgain(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 7, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	updateAll(d, put("p1", 1, 7, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	if got := actions(t, d); strings.Join(got, " ") != "t256 p256" {
		t.Fatalf("commands %q, want one transmit and one placement", got)
	}
	// other data under the same id is transmitted, under the same id
	updateAll(d, put("p1", 1, 8, []byte("new pixels"), 1<<20))
	if got := actions(t, d); strings.Join(got, " ") != "t256 p256 t256" {
		t.Fatalf("commands %q, want the new gen transmitted", got)
	}
}

func TestAPlacementChangeSendsOnlyThePlacement(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	before := len(commands(t, d))
	d.Update(place("p1", 1, 6, 4))
	cs := commands(t, d)[before:]
	if len(cs) != 2 || cs[0].Action != graphics.ActionDelete || cs[0].Delete != 'i' ||
		cs[1].Action != graphics.ActionPlace || cs[1].Cols != 6 || cs[1].Rows != 4 {
		t.Fatalf("commands %+v, want the old placement deleted (data kept) and the new one", cs)
	}
	for _, c := range cs {
		if c.ID != 256 {
			t.Errorf("command %+v, want image 256", c)
		}
	}
}

func TestADeleteNeverOvertakesItsTransmit(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	d.HoldRaw()
	updateAll(d, put("p1", 1, 1, bytes.Repeat([]byte("x"), 3<<20), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	d.Update(del("p1", 1))
	// the transmit is under way: the rest of it, its placement and its
	// free wait for the echo of each Raw before them
	if n := len(d.Raw()); n != 1 {
		t.Fatalf("%d Raws before an echo, want one", n)
	}
	for d.Echo() {
	}
	// the placement, queued behind the transmit, went with the image
	got := strings.Join(actions(t, d), " ")
	if !strings.HasPrefix(got, "t256 + ") || !strings.HasSuffix(got, "+ I256") || strings.Contains(got, "p256") {
		t.Fatalf("commands %q, want the whole transmit, then its free", got)
	}
	for _, r := range d.Raw() {
		if len(r) > 1<<20 {
			t.Errorf("a Raw of %d bytes, want at most 1 MiB", len(r))
		}
	}
	// a free of an image whose transmit has not started cancels it
	d2 := showImages(t, true, imageRows, nil)
	d2.HoldRaw()
	updateAll(d2, put("p1", 1, 1, []byte("first"), 1<<20))
	updateAll(d2, put("p1", 2, 1, []byte("second"), 1<<20))
	d2.Update(del("p1", 2))
	for d2.Echo() {
	}
	if got := strings.Join(actions(t, d2), " "); got != "t256" {
		t.Errorf("commands %q, want only the first image: the second went before it was sent", got)
	}
}

func TestADeletedImageIsFreedOutside(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	d.Update(del("p1", 1))
	if got := strings.Join(actions(t, d), " "); got != "t256 p256 I256" {
		t.Fatalf("commands %q, want the free (a=d,d=I) of 256 last", got)
	}
	// the cells keep the image's id; a new image under it goes out under
	// it again
	d.Screen()
	if got := fgAt(d, 0, 0); got != 256 {
		t.Errorf("cell 0,0 names %#x, want 256", got)
	}
	updateAll(d, put("p1", 1, 2, []byte("again"), 1<<20))
	if got := strings.Join(actions(t, d), " "); got != "t256 p256 I256 t256" {
		t.Errorf("commands %q, want the new image under 256", got)
	}
}

func TestImagesOfAPaneThatLeavesTheLayoutAreFreed(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	updateAll(d, put("p2", 1, 1, []byte("two"), 1<<20))
	// p2 is closed: the state shows p1 alone
	s := snapshot("", proto.Pane{ID: "p1", Program: "zsh"})
	s.Rev = 2
	d.F.SetState(s)
	d.Update(fleet.Update{Kind: fleet.Frame, Frame: proto.Encode(s)})
	if got := strings.Join(actions(t, d), " "); got != "t256 t257 I257" {
		t.Fatalf("commands %q, want p2's image (257) freed and p1's kept", got)
	}
	// an image message of p2 now is held for the state, and dropped once
	// a read after it does not show p2
	updateAll(d, put("p2", 2, 1, []byte("late"), 1<<20))
	if got := strings.Join(actions(t, d), " "); got != "t256 t257 I257" {
		t.Errorf("commands %q, want nothing for a pane that is not shown", got)
	}
}

func TestAnImageOfAPaneShownBeforeTheStateIsReadIsHeldUntilItIs(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	// p3 is split off; its frame and image come before the client read
	// the state that shows it
	s := snapshot(proto.SplitRight, proto.Pane{ID: "p1", Program: "zsh"}, proto.Pane{ID: "p2", Program: "zsh"},
		proto.Pane{ID: "p3", Program: "zsh"})
	s.Rev = 2
	d.F.SetState(s)
	updateAll(d, put("p3", 1, 1, []byte("three"), 1<<20))
	if got := strings.Join(actions(t, d), " "); got != "t256" {
		t.Fatalf("commands %q, want the image of p3 transmitted once the state showed p3", got)
	}
}

func TestASwitchToAnotherTargetFreesEveryImage(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	updateAll(d, put("p2", 1, 1, []byte("two"), 1<<20))
	// the same session shown again keeps them
	s := snapshot(proto.SplitRight, proto.Pane{ID: "p1", Program: "zsh"}, proto.Pane{ID: "p2", Program: "zsh"})
	d.Update(shown("", s))
	if got := strings.Join(actions(t, d), " "); got != "t256 t257" {
		t.Fatalf("commands %q after the same view again, want both images kept", got)
	}
	// another machine's session with a pane p1 of its own
	other := shown("macmini", s)
	d.Update(other)
	if got := strings.Join(actions(t, d), " "); got != "t256 t257 I256 I257" {
		t.Fatalf("commands %q after a switch, want every image freed", got)
	}
	// its p1's image 1 gets an id of its own
	d.Update(frame("p1", 1, 12, 5, true, imageRows...))
	updateAll(d, put("p1", 1, 1, []byte("macmini"), 1<<20))
	got := transmitted(t, d)
	if len(got[258]) != 1 || string(got[258][0]) != "macmini" {
		t.Errorf("transmits %v, want the other machine's image under 258", got)
	}
}

func TestAStaleOrBrokenViewFreesEveryImage(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	d.Update(fleet.Update{Kind: fleet.Stale})
	if got := strings.Join(actions(t, d), " "); got != "t256 I256" {
		t.Fatalf("commands %q, want the image freed when the view turned stale", got)
	}
	d.Screen()
	// row 0 is under the banner
	if c := client.CanvasOf(d.M).At(0, 1); strings.HasPrefix(c.S, ph) {
		t.Errorf("cell 0,1 %+v of a stale view, want it blank: its image is gone", c)
	}

	d = showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	d.Update(frame("p1", 7, 12, 5, false, "out of order"))
	if got := strings.Join(actions(t, d), " "); got != "t256 I256" {
		t.Fatalf("commands %q, want the image freed when a frame broke the view", got)
	}
}

// TestImagesLostFreesEveryImageAndTheResendStartsAgain: the fleet dropped
// image messages the window did not take in time, a delete among them
// perhaps, so the window frees every image it has, its transfer under way
// and its held messages too; what the server sends again then is
// transmitted anew under new ids.
func TestImagesLostFreesEveryImageAndTheResendStartsAgain(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	updateAll(d, put("p2", 1, 1, []byte("two"), 1<<20))
	d.Update(put("p2", 2, 1, []byte("half"), 2)[0]) // a transfer under way
	d.Update(fleet.Update{Kind: fleet.ImagesLost})
	if got := strings.Join(actions(t, d), " "); got != "t256 p256 t257 I256 I257" {
		t.Fatalf("commands %q, want both images freed", got)
	}
	// the rest of the transfer under way is no image
	d.Update(put("p2", 2, 1, []byte("half"), 2)[1])
	// the server sends the images again, same gens: new ids
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	if got := strings.Join(actions(t, d), " "); got != "t256 p256 t257 I256 I257 t258 p258" {
		t.Fatalf("commands %q, want the image transmitted and placed again under a new id", got)
	}
}

func TestQuittingFreesEveryImageBeforeTheScreenIsLeft(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	updateAll(d, put("p2", 1, 1, []byte("two"), 1<<20))
	d.Key("ctrl+space")
	d.Key("d")
	if got := strings.Join(actions(t, d), " "); got != "t256 t257 I256 I257" {
		t.Fatalf("commands %q, want every image freed as the program quits", got)
	}
	if d.Quit() {
		t.Fatal("the program quit at once; it waits until bubbletea wrote the frees")
	}
	d.Advance(time.Second)
	if !d.Quit() {
		t.Fatal("the program did not quit after the frees were written")
	}

	// without images to free it quits at once
	d = showImages(t, true, imageRows, nil)
	d.Key("ctrl+space")
	d.Key("d")
	if !d.Quit() {
		t.Fatal("without images the program did not quit at once")
	}
}

func TestAResumeAsksTheServerToResendAndTransmitsAgain(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	d.F.Reset()
	d.Send(tea.ResumeMsg{})
	if in := inputsOf(d.F, proto.TypeImageResend); len(in) != 1 {
		t.Fatalf("image.resend sent %d times after a resume, want once", len(in))
	}
	// the server sends the image again, same gen: it is transmitted again,
	// under the same id
	updateAll(d, put("p1", 1, 1, []byte("pixels"), 1<<20))
	d.Update(place("p1", 1, 3, 2))
	if got := strings.Join(actions(t, d), " "); got != "t256 p256 t256 p256" {
		t.Fatalf("commands %q, want the image and its placement again", got)
	}
}

func TestGraphicsNeedTrueColourAndAskForTheImagesOnceOn(t *testing.T) {
	d := clienttest.New(t, client.Options{Graphics: true})
	d.Send(tea.ColorProfileMsg{Profile: colorprofile.ANSI256})
	if in := inputsOf(d.F, proto.TypeImageResend); len(in) != 0 {
		t.Fatalf("image.resend in 256 colours: %d, want none", len(in))
	}
	d.Send(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	if in := inputsOf(d.F, proto.TypeImageResend); len(in) != 1 {
		t.Fatalf("image.resend once in 24-bit colour: %d, want one", len(in))
	}
}

func TestAnInactiveViewKeepsTheIdsOfPlaceholderCells(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	d.Screen()
	want := fgAt(d, 0, 0)
	if want == 0 {
		t.Fatal("cell 0,0 names no image before the switch")
	}
	d.Update(switching())
	d.Screen()
	for x := range 3 {
		if got := fgAt(d, x, 1); got != want {
			t.Errorf("cell %d,1 names %#x while a switch is pending, want %#x", x, got, want)
		}
	}
	inactive := chrome.Plain{}.Inactive(client.ChromeStateOf(d.M), screen.Style{})
	if st := client.CanvasOf(d.M).At(4, 0).Style; st != inactive {
		t.Errorf("the text after the image is %+v, want inactive %+v", st, inactive)
	}
}

func TestASelectionDoesNotRecolourPlaceholderCells(t *testing.T) {
	d := showModes(t, client.Options{Graphics: true}, proto.Modes{}, 0, 0, imageRows...)
	d.Send(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	d.Screen()
	want := fgAt(d, 1, 0)
	d.Send(press(0, 0))
	d.Send(drag(5, 0))
	if modeOf(d) != "copy" {
		t.Fatalf("mode %q, want copy", modeOf(d))
	}
	d.Screen()
	for x := range 3 {
		c := client.CanvasOf(d.M).At(x, 0)
		if !strings.HasPrefix(c.S, ph) || c.Style.Fg != (screen.Color{Kind: 3, V: want}) || c.Style.Bg != (screen.Color{}) {
			t.Errorf("selected placeholder %d is %+v, want it as before with foreground %#x", x, c, want)
		}
	}
	if c := client.CanvasOf(d.M).At(4, 0); c.Style == (screen.Style{}) {
		t.Errorf("the selected x is %+v, want it highlighted", c)
	}
}

func TestPendingTransfersAboveTheBoundAreDroppedQuietly(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	client.SetImagePendingMax(d.M, 64<<10)
	d.HoldRaw()
	d.F.Reset()
	updateAll(d, put("p1", 1, 1, bytes.Repeat([]byte("a"), 40<<10), 1<<20))
	// 40 KiB is on its way as 54 KiB of base64: 20 KiB more do not fit
	updateAll(d, put("p1", 2, 1, bytes.Repeat([]byte("b"), 20<<10), 1<<20))
	for d.Echo() {
	}
	// once it was written, the next fits again
	updateAll(d, put("p1", 3, 1, []byte("c"), 1<<20))
	for d.Echo() {
	}
	var got []string
	for _, a := range actions(t, d) {
		if a != "+" {
			got = append(got, a)
		}
	}
	if strings.Join(got, " ") != "t256 t257" {
		t.Errorf("transmits %q, want the first and the third image, the second dropped", got)
	}
	if st := client.ChromeStateOf(d.M); st.Notice != "" {
		t.Errorf("notice %q, want none: the drop is quiet", st.Notice)
	}
	if dr := d.F.CallsOf("Drop"); len(dr) != 0 {
		t.Errorf("the link was dropped: %v", dr)
	}
}

// graphicsClient runs the client with graphics in 24-bit colour on a pipe
// terminal, showing p1 (80 by 23) with imageRows, and returns once
// graphics are on; push is what reaches the model next, as early as a
// fast local server sends it.
func graphicsClient(t *testing.T) (f *clienttest.Fleet, term *pipeTerminal, wait func() error, push func(...fleet.Update)) {
	t.Helper()
	f = clienttest.NewFleet()
	s := snapshot("", proto.Pane{ID: "p1", Program: "zsh"})
	f.SetState(s)
	f.Push(online())
	term = newPipeTerminal(t)
	wait = runClientWith(t, f, term, client.Options{Graphics: true}, tea.WithColorProfile(colorprofile.TrueColor))
	// graphics are on once the model asked for the images (syncGraphics),
	// right as the program starts
	deadline := time.Now().Add(5 * time.Second)
	for len(inputsOf(f, proto.TypeImageResend)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("graphics never came on")
		}
		time.Sleep(50 * time.Microsecond)
	}
	push = func(us ...fleet.Update) {
		for _, u := range us {
			f.Push(u)
		}
	}
	push(shown("", s), frame("p1", 1, 80, 23, true, imageRows...))
	return f, term, wait, push
}

// TestAnImageThatComesBeforeTheFirstFrameIsWrittenOnTheAlternateScreen:
// bubbletea writes what a Raw queued before the frame of the same tick,
// and enters the alternate screen with its first frame. An image that a
// fast server sends right as the program starts must not go out before
// that frame, or it lands on the main screen while its cells are drawn on
// the alternate one.
func TestAnImageThatComesBeforeTheFirstFrameIsWrittenOnTheAlternateScreen(t *testing.T) {
	_, term, _, push := graphicsClient(t)
	push(put("p1", 1, 1, []byte("early pixels"), 1<<20)...)
	push(place("p1", 1, 3, 2))
	term.waitFor(t, "\x1b_Ga=t,")
	out := term.output()
	enter, transmit := strings.Index(out, "\x1b[?1049h"), strings.Index(out, "\x1b_Ga=t,")
	if enter < 0 || enter > transmit {
		t.Fatalf("the transmit is at %d and the alternate screen entered at %d; want it entered first: %q", transmit, enter, out[:min(len(out), transmit+40)])
	}
}

// TestSigtermFreesTheImagesBeforeTheAlternateScreenIsLeft: bubbletea
// turns SIGTERM into a tea.QuitMsg, which it acts on before Update sees
// it. The client ends as a detach does: the frees of its images reach the
// terminal before the program leaves the alternate screen.
func TestSigtermFreesTheImagesBeforeTheAlternateScreenIsLeft(t *testing.T) {
	_, term, wait, push := graphicsClient(t)
	push(put("p1", 1, 1, []byte("pixels"), 1<<20)...)
	push(place("p1", 1, 3, 2))
	term.waitFor(t, "\x1b_Ga=p,U=1,i=256,")
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := wait(); err != nil {
		t.Fatalf("Run after SIGTERM = %v, want nil", err)
	}
	// the pipe's reader may not have read the last writes yet
	term.waitFor(t, "\x1b[?1049l")
	out := term.output()
	free, leave := strings.Index(out, "\x1b_Ga=d,d=I,i=256,"), strings.LastIndex(out, "\x1b[?1049l")
	if free < 0 || leave < 0 || free > leave {
		t.Fatalf("the free of 256 is at %d and the alternate screen left at %d; want the free first", free, leave)
	}
}

func TestIdsOfDeletedImagesAreGivenBackToThePaneButNeverGivenAgain(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	d.Screen()
	if got := fgAt(d, 0, 0); got != 256 {
		t.Fatalf("the cells of image 1 name %#x, want 256", got)
	}
	// a viewer shows images one at a time, each under an id of its own,
	// and deletes each before the next: 2 * graphics.MaxImages ids in all
	// with image 1, whose cells are on the screen
	last := uint32(2 * graphics.MaxImages)
	for id := uint32(2); id <= last; id++ {
		updateAll(d, put("p1", id, 1, []byte("x"), 1<<20))
		d.Update(del("p1", id))
	}
	// the next one still gets an id, a new one
	updateAll(d, put("p1", last+1, 1, []byte("one more"), 1<<20))
	next := 256 + last
	if got := transmitted(t, d)[next]; len(got) != 1 || string(got[0]) != "one more" {
		t.Fatalf("transmits under %#x: %q; want the image after %d others under it", next, got, last)
	}
	// an image whose id was given back gets a new one when it comes again
	updateAll(d, put("p1", 5, 2, []byte("five again"), 1<<20))
	if got := transmitted(t, d)[next+1]; len(got) != 1 || string(got[0]) != "five again" {
		t.Fatalf("transmits under %#x: %q; want image 5 again under a new id", next+1, got)
	}
	// image 1, named by cells, kept its id
	d.Screen()
	if got := fgAt(d, 0, 0); got != 256 {
		t.Errorf("the cells of image 1 name %#x, want 256 still", got)
	}
}

// TestPlaceholderIdsWithoutImagesAreGivenBackOnceNoCellNamesThem: cells
// that name images that never come take ids too; once the pane's screen
// no longer names them, their ids go to the images that come.
func TestPlaceholderIdsWithoutImagesAreGivenBackOnceNoCellNamesThem(t *testing.T) {
	d := showImages(t, true, nil, nil)
	rowOf := func(id int) string {
		return "\x1b[0;38;2;0;" + strconv.Itoa(id>>8) + ";" + strconv.Itoa(id&0xff) + "m" + ph + d0 + d0 + "\x1b[0m"
	}
	seq := uint64(2)
	for id := 1; id <= 2*graphics.MaxImages; id += 4 {
		d.Update(frame("p1", seq, 12, 5, false, rowOf(id), rowOf(id+1), rowOf(id+2), rowOf(id+3)))
		seq++
		d.Screen()
	}
	// every id of the pane is taken; image 9000, named by a cell now,
	// gets one
	d.Update(frame("p1", seq, 12, 5, false, rowOf(9000), "", "", ""))
	d.Screen()
	if got := fgAt(d, 0, 0); got != 256+2*graphics.MaxImages {
		t.Fatalf("the cell of image 9000 names %#x, want the next id %#x", got, 256+2*graphics.MaxImages)
	}
}

func TestTheDataHeldForTheTerminalNeverExceedsItsBound(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	const max = 64 << 10
	client.SetImagePendingMax(d.M, max)
	d.HoldRaw()
	// 40 KiB go out as about 55 KiB of transmit; 9 KiB more fit the bound
	// as data but not as the 12 KiB of their transmit
	for _, u := range append(put("p1", 1, 1, bytes.Repeat([]byte("a"), 40<<10), 1<<20), put("p1", 2, 1, bytes.Repeat([]byte("b"), 9<<10), 1<<20)...) {
		d.Update(u)
		if n := client.ImagePendingOf(d.M); n > max {
			t.Fatalf("the window holds %d bytes for the terminal, more than %d", n, max)
		}
	}
	for d.Echo() {
	}
	var got []string
	for _, a := range actions(t, d) {
		if a != "+" {
			got = append(got, a)
		}
	}
	if strings.Join(got, " ") != "t256" {
		t.Errorf("transmits %q, want the first image alone", got)
	}
	if n := client.ImagePendingOf(d.M); n != 0 {
		t.Errorf("the window holds %d bytes once everything was written, want 0", n)
	}
}

// TestHeldImageMessagesAreBoundedAndAskedForAgainOnceTheStateIsRead: while
// the state read that would show a pane is late, the messages of its
// images are held, placements too, which carry no data. Past the bound
// nothing more is held: every image is freed, since a message dropped may
// have been a delete, and once the state is read the server is asked for
// every image again.
func TestHeldImageMessagesAreBoundedAndAskedForAgainOnceTheStateIsRead(t *testing.T) {
	d := showImages(t, true, imageRows, nil)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	d.F.HoldState()
	d.F.Reset()
	updateAll(d, put("p3", 1, 1, []byte("three"), 1<<20))
	many := make([]proto.ImagePlacement, proto.MaxImagePlacements)
	for i := range many {
		many[i] = proto.ImagePlacement{ID: uint32(i + 1), Cols: 3, Rows: 2}
	}
	pl := fleet.Update{Kind: fleet.Image, Frame: proto.Encode(proto.ImagePlace{Pane: "p3", ID: 1, Placements: many})}
	most := 0
	for range 5 * graphics.MaxImages {
		d.Update(pl)
		most = max(most, client.HeldImagesOf(d.M))
	}
	if most > 4*graphics.MaxImages {
		t.Fatalf("%d image messages held, want at most %d", most, 4*graphics.MaxImages)
	}
	if got := strings.Join(actions(t, d), " "); got != "t256 I256" {
		t.Fatalf("commands %q, want p1's image freed at the overflow", got)
	}
	if n := len(inputsOf(d.F, proto.TypeImageResend)); n != 0 {
		t.Fatalf("image.resend sent %d times before the state was read", n)
	}
	// the read comes: the server is asked for every image, once
	s := snapshot(proto.SplitRight, proto.Pane{ID: "p1", Program: "zsh"}, proto.Pane{ID: "p2", Program: "zsh"},
		proto.Pane{ID: "p3", Program: "zsh"})
	s.Rev = 2
	d.F.SetState(s)
	gets := stateGets(d.F)
	if len(gets) == 0 {
		t.Fatal("no state read was asked for")
	}
	d.Reply(proto.Request(gets[0].ID, s))
	if n := len(inputsOf(d.F, proto.TypeImageResend)); n != 1 {
		t.Fatalf("image.resend sent %d times after the state was read, want once", n)
	}
	if n := client.HeldImagesOf(d.M); n != 0 {
		t.Errorf("%d image messages still held", n)
	}
	// what the server sends again is shown
	updateAll(d, put("p3", 1, 1, []byte("three"), 1<<20))
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	if got := strings.Join(actions(t, d), " "); got != "t256 I256 t257 t258" {
		t.Errorf("commands %q, want both images again under new ids", got)
	}
}

// TestAShownAnewOfTheSameSessionFreesEveryImage: the fleet says a Shown of
// the session the window shows is anew when the server showed something
// else between (a switch it accepted and the user rolled back): the
// server sends that view's images from scratch, and the window cannot
// tell which of those it holds were deleted meanwhile.
func TestAShownAnewOfTheSameSessionFreesEveryImage(t *testing.T) {
	d := showImages(t, true, imageRows, imageRows)
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	updateAll(d, put("p2", 1, 1, []byte("two"), 1<<20))
	s := snapshot(proto.SplitRight, proto.Pane{ID: "p1", Program: "zsh"}, proto.Pane{ID: "p2", Program: "zsh"})
	again := shown("", s)
	again.Anew = true
	d.Update(again)
	if got := strings.Join(actions(t, d), " "); got != "t256 t257 I256 I257" {
		t.Fatalf("commands %q after a Shown anew of the same session, want every image freed", got)
	}
	// p1's image comes again, same gen: it is transmitted
	d.Update(frame("p1", 1, 12, 5, true, imageRows...))
	updateAll(d, put("p1", 1, 1, []byte("one"), 1<<20))
	if got := transmitted(t, d)[258]; len(got) != 1 || string(got[0]) != "one" {
		t.Errorf("transmits %v, want p1's image again under 258", transmitted(t, d))
	}
}
