package tui

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"devtools/internal/screen"
)

// Kitty graphics with Unicode placeholders (section 8 of docs/ai-plan.md,
// "Images"), for a terminal outside devtools known to draw them. As it
// starts, the view sends the query (a=q with an image of one pixel), then
// XTVERSION, then DA1, which every terminal answers, in that order. A
// terminal that knows the protocol answers the query before DA1; one that
// does not answers DA1 alone. But answering the query says nothing of
// Unicode placeholders (a virtual placement, U=1): kitty before 0.28 and
// other terminals that take kitty images do not draw them, and would show
// the placeholders as unknown characters while q=2 hides every error. So
// kitty graphics are used only when the query's OK came before DA1's
// answer and XTVERSION named a terminal that draws placeholders
// (drawsPlaceholders: kitty from 0.28, Ghostty from 1.0); never inside a
// devtools pane (Options.InPane: the multiplexer keeps no images); and
// only on a terminal that reported 24-bit colour, since a placeholder
// carries its image's id in its foreground colour, which a smaller
// profile would round.
//
// Each image is transmitted once (a=T, U=1: a virtual placement of the
// image's cells, q=2: no answers), in chunks of at most kittyChunk bytes
// of base64 (m=1, then m=0) when it is longer, through tea.Raw. A Raw is
// written before the frame of the same tick, and one from Init before the
// alternate screen is entered (P0), so the transmit of an image goes out
// kittyDelay after a frame drew its cells: by then that frame, and with
// the first one the switch to the alternate screen, has been written.
// After the program comes back to the screen (tea.ResumeMsg) every image
// is sent again, since kitty may keep images per screen. The image's
// cells are U+10EEEE placeholders, each with the diacritics of its row
// and column and the image's id as its foreground, and they go through
// the cell diff like any text. An image is freed (a=d) when the cache lets
// it go (imageStore), and every image kitty has is freed before the view
// quits (imageStore.quit), so none outlives it in the terminal.
//
// The PNG of a transmit is made on a goroutine of its own and comes back
// to Update (kittyEncodedMsg), which writes it only if its image is still
// drawn: one let go meanwhile is never sent, so never needs a free. Every
// kitty command goes out through one queue (imageStore.out), one Raw at
// a time: bubbletea writes a Raw when its message reaches the event loop,
// and Raws of commands that run at once may arrive in any order, so the
// next is returned only once Update saw the last one come back
// (tea.RawMsg of a kittyOutput, which bubbletea hands the model after it
// queued its bytes). So a free never overtakes the transmit of its image.

// kittyQueryID is the id of the image of the query; no image of the view
// takes it (kittyFirstID).
const kittyQueryID = 31

// kittyFirstID is the id of the first image the view transmits; ids then
// count up, are never used twice in a run, and stay below 1<<24, the
// largest id a 24-bit foreground carries.
const kittyFirstID = 0x100

// kittyOutput is the text of a Raw of kitty commands: its type tells the
// echo of that Raw (tea.RawMsg) from others.
type kittyOutput string

// kittyEncodedMsg is the transmit of image id made on a goroutine: data
// is the whole of its commands. gen is the store's tickGen when it was
// started; one of before a resume is dropped.
type kittyEncodedMsg struct {
	id   uint32
	gen  uint64
	data string
}

// kittyChunk is the most bytes of base64 one escape of a transmit carries.
const kittyChunk = 4096

// kittyDelay is how long after a frame drew an image's cells its transmit
// goes out: three frames, so the frame has been written in any case.
const kittyDelay = 3 * time.Second / 60

// The keys of a transmit's chunks that kitty.Options does not write: one
// more chunk follows, or this was the last.
const (
	keyKittyMore = "m=1"
	keyKittyLast = "m=0"
)

// kittyProbe is where the view stands with the query.
type kittyProbe uint8

const (
	kittyUnasked  kittyProbe = iota // no query was sent (inside a pane, no input)
	kittyAsked                      // the query and DA1 were sent; neither answer came
	kittyAnswered                   // kitty answered the query; DA1's answer did not come yet
	kittyDecided                    // DA1 was answered: kitty is on or off for good
)

// kittyState is what the view knows of kitty graphics: where the query
// stands, whether kitty is on, and whether a tick of kittyDelay is on its
// way.
type kittyState struct {
	probe kittyProbe
	on    bool
	// placeholders: XTVERSION named a terminal that draws Unicode
	// placeholders, while the query was still undecided.
	placeholders bool
	ticking      bool
	nextID       uint32
}

// kittyTickMsg is the tick of kittyDelay: the images drawn in the last
// frame are transmitted. gen is the store's tickGen when it was started;
// a tick of before a resume is dropped.
type kittyTickMsg struct{ gen uint64 }

// kittyQuery is the kitty graphics query, an image of one black pixel to
// be checked and not kept, followed by XTVERSION and DA1.
func kittyQuery() string {
	o := kitty.Options{ID: kittyQueryID, Action: kitty.Query, Format: kitty.RGB, ImageWidth: 1, ImageHeight: 1}
	return ansi.KittyGraphics([]byte(base64.StdEncoding.EncodeToString([]byte{0, 0, 0})), o.Options()...) +
		ansi.RequestNameVersion + ansi.RequestPrimaryDeviceAttributes
}

// drawsPlaceholders reports whether the terminal that answered XTVERSION
// with version draws kitty's Unicode placeholders: kitty from 0.28.0,
// which answers "kitty(0.35.2)", and Ghostty from 1.0, which answers
// "ghostty 1.1.3" (a build of its tip adds "-main+<commit>"). Any other
// answer, none, and an embedding of Ghostty's engine ("libghostty", which
// a multiplexer that keeps no images may answer with) do not count.
func drawsPlaceholders(version string) bool {
	if v, ok := strings.CutPrefix(version, keyKittyVersion); ok && strings.HasSuffix(v, ")") {
		return versionAtLeast(strings.TrimSuffix(v, ")"), 0, 28)
	}
	if v, ok := strings.CutPrefix(version, keyGhosttyVersion); ok {
		return versionAtLeast(v, 1, 0)
	}
	return false
}

// The starts of the XTVERSION answers of kitty and Ghostty; names, never
// shown.
const (
	keyKittyVersion   = "kitty("
	keyGhosttyVersion = "ghostty "
)

// versionAtLeast reports whether v, a version that starts with
// major.minor in decimal digits, is at least major.minor; false when it
// does not start so.
func versionAtLeast(v string, major, minor int) bool {
	num := func() (int, bool) {
		n, i := 0, 0
		for ; i < len(v) && i < 9 && v[i] >= '0' && v[i] <= '9'; i++ {
			n = n*10 + int(v[i]-'0')
		}
		v = v[i:]
		return n, i > 0
	}
	ma, ok := num()
	if !ok || !strings.HasPrefix(v, ".") {
		return false
	}
	v = v[1:]
	mi, ok := num()
	if !ok {
		return false
	}
	return ma > major || ma == major && mi >= minor
}

// kittyTransmit is the transmit of the image data (a PNG) under id with a
// virtual placement of cols by rows cells, quiet: one escape when its
// base64 fits kittyChunk bytes, else chunks of kittyChunk bytes, the first
// with every key and m=1, the others with m=1 and the last with m=0 alone
// (and q=2, which kitty takes in every chunk).
func kittyTransmit(id uint32, cols, rows int, data []byte) string {
	o := kitty.Options{ID: int(id), Action: kitty.TransmitAndPut, Format: kitty.PNG, VirtualPlacement: true, Columns: cols, Rows: rows, Quiet: 2}
	payload := base64.StdEncoding.EncodeToString(data)
	opts := o.Options()
	if len(payload) <= kittyChunk {
		return ansi.KittyGraphics([]byte(payload), opts...)
	}
	quiet := (&kitty.Options{Quiet: 2}).Options()
	var b strings.Builder
	for first := true; payload != ""; first = false {
		n := min(len(payload), kittyChunk)
		chunk := payload[:n]
		payload = payload[n:]
		keys := quiet
		if first {
			keys = opts
		}
		m := keyKittyMore
		if payload == "" {
			m = keyKittyLast
		}
		b.WriteString(ansi.KittyGraphics([]byte(chunk), append(append([]string(nil), keys...), m)...))
	}
	return b.String()
}

// kittyFree frees the image id and its data, quietly.
func kittyFree(id uint32) string {
	o := kitty.Options{ID: int(id), Action: kitty.Delete, Delete: kitty.DeleteID, DeleteResources: true, Quiet: 2}
	return ansi.KittyGraphics(nil, o.Options()...)
}

// placeholderCells are the cells of image id at cols by rows: U+10EEEE
// with the diacritic of its row and that of its column, the id as its
// foreground in RGB, one cell wide. cols and rows are at most the number
// of diacritics (maxPlaceholder).
func placeholderCells(id uint32, cols, rows int) [][]screen.Cell {
	fg := screen.Color{Kind: 3, V: id & 0xffffff}
	out := make([][]screen.Cell, rows)
	for r := range rows {
		line := make([]screen.Cell, cols)
		for c := range cols {
			line[c] = screen.Cell{S: string([]rune{kitty.Placeholder, kitty.Diacritic(r), kitty.Diacritic(c)}), W: 1, Style: screen.Style{Fg: fg}}
		}
		out[r] = line
	}
	return out
}

// maxPlaceholder bounds the columns and the rows of an image kitty draws:
// a placeholder names its row and column with one of this many
// diacritics.
var maxPlaceholder = countDiacritics()

// countDiacritics counts the diacritics kitty.Diacritic knows: past the
// last it returns the first again.
func countDiacritics() int {
	n := 1
	for kitty.Diacritic(n) != kitty.Diacritic(0) {
		n++
	}
	return n
}

// pngOf is img encoded as a PNG, fast rather than small: what a transmit
// carries.
func pngOf(img image.Image) []byte {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&b, img); err != nil {
		return nil
	}
	return b.Bytes()
}

// probeKitty is the command of the query, sent as the view starts; nil
// when the view does not probe (inside a pane, or with no input to read
// the answers from, which would then reach the shell).
func (m *Model) probeKitty() tea.Cmd {
	k := &m.imgs.kitty
	if !m.imgs.probe || k.probe != kittyUnasked {
		return nil
	}
	k.probe = kittyAsked
	return tea.Raw(kittyQuery())
}

// kittyAnswer takes an answer of the terminal to a kitty graphics
// command: only that to the query counts, and only an OK before DA1's
// answer.
func (m *Model) kittyAnswer(ev uv.KittyGraphicsEvent) {
	k := &m.imgs.kitty
	if ev.Options.ID != kittyQueryID || k.probe != kittyAsked {
		return
	}
	if bytes.HasPrefix(ev.Payload, []byte(keyKittyOK)) {
		k.probe = kittyAnswered
	}
}

// keyKittyOK is the payload of kitty's answer to a command that
// succeeded.
const keyKittyOK = "OK"

// terminalVersion takes the answer to XTVERSION while the query is
// undecided: whether the terminal draws placeholders.
func (m *Model) terminalVersion(version string) {
	k := &m.imgs.kitty
	if k.probe == kittyAsked || k.probe == kittyAnswered {
		k.placeholders = drawsPlaceholders(version)
	}
}

// deviceAttributes takes the answer to DA1: the query is decided, with
// kitty on when it answered first and the terminal draws placeholders.
func (m *Model) deviceAttributes() {
	k := &m.imgs.kitty
	switch k.probe {
	case kittyAsked:
		k.probe = kittyDecided
	case kittyAnswered:
		k.probe, k.on = kittyDecided, k.placeholders
	}
}

// resumed is the program back on the screen after a suspend: the
// alternate screen was left and entered again, so every image is sent
// again once a frame has drawn it.
func (m *Model) resumed() {
	m.imgs.unsend()
	m.dirtyAll()
}

// kittyTick sends the images drawn in the last frame that kitty does not
// have yet.
func (m *Model) kittyTick(msg kittyTickMsg) tea.Cmd {
	if msg.gen != m.imgs.tickGen {
		return nil
	}
	m.imgs.kitty.ticking = false
	return m.imgs.transmits()
}

// quit ends the program: at once, or once the frees of every image kitty
// has are written (imageStore.quit). A view shown in place as a child
// leaves that to the top view, which shares its store: its quit only
// takes it back to the parent.
func (m *Model) quit() tea.Cmd {
	m.quitting = true
	if m.nested {
		return tea.Quit
	}
	return m.imgs.quit()
}
