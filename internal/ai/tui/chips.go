package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/harness"
	"devtools/internal/clipboard"
	"devtools/internal/screen"
	"devtools/internal/ui"
)

// Images attached to a message (section 8 of docs/ai-plan.md, "Composer").
// An image is a chip in the composer's text: one rune of Unicode's
// supplementary private use area A stands for it in the text, which the
// editor measures, moves over and deletes as one cluster drawn as its
// label, [image name]. So a backspace takes a whole chip, any edit that
// takes the rune takes the image, and the chips go with the message in
// the order they stand. clean drops those runes from typed and pasted
// text, so only InsertChip makes one.
//
// A chip comes from a paste that is nothing but the paths of image files
// (what prefix ] pastes: absolute, each shell-quoted where it needs it),
// or from ctrl+v, which reads the clipboard (Options.Clipboard): copied
// image files become chips, an image becomes a file (Options.SaveImage)
// and its path a chip, and text is inserted as text. The message carries
// each image by its path only; the host reads the file, bounded, and
// sniffs its type (host/images.go), and a file that is no image is
// refused there with an error the view toasts.

// The runes that stand for chips: the supplementary private use area A,
// which no text of the user's would hold.
const (
	chipFirst rune = 0xF0000
	chipLast  rune = 0xFFFFD
)

// isChip reports whether r is a rune that stands for a chip.
func isChip(r rune) bool { return r >= chipFirst && r <= chipLast }

// chip is one image attached in the composer: the path the message sends
// and the label the composer draws.
type chip struct {
	path, label string
}

// chipLabelName bounds the file name a chip's label shows, in bytes.
const chipLabelName = 40

// imageExts are the extensions of the files a paste takes for images, in
// lower case: the four types the host takes (host/images.go sniffs the
// bytes; the name only decides what a paste becomes).
var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

// clipboardWait bounds a read of the clipboard and the writing of its
// image.
const clipboardWait = 10 * time.Second

// chipCount is the number of chips the text holds.
func (c *composer) chipCount() int {
	n := 0
	for _, r := range c.s {
		if _, ok := c.chips[r]; ok && isChip(r) {
			n++
		}
	}
	return n
}

// InsertChip inserts a chip for the image at path, drawn as label, at the
// cursor, and moves the cursor after it. It reports false, and inserts
// nothing, when the text holds harness.MaxImages chips already or every
// chip rune has been used.
func (c *composer) InsertChip(path, label string) bool {
	if c.chipCount() >= harness.MaxImages {
		return false
	}
	if c.nextChip == 0 {
		c.nextChip = chipFirst
	}
	if c.nextChip > chipLast {
		return false
	}
	r := c.nextChip
	c.nextChip++
	if c.chips == nil {
		c.chips = map[rune]chip{}
	}
	// The records of the chips an edit took go, so that they are at most
	// harness.MaxImages and none comes back with its rune.
	for old := range c.chips {
		if !strings.ContainsRune(c.s, old) {
			delete(c.chips, old)
		}
	}
	c.chips[r] = chip{path: path, label: label}
	t := string(r)
	c.s = c.s[:c.cur] + t + c.s[c.cur:]
	c.cur += len(t)
	c.want = -1
	return true
}

// cluster is the length in bytes and the width in cells of the cluster at
// byte offset i: a chip is one cluster as wide as its label. A cluster of
// the canvas that holds a chip's rune after its start (a prepended mark)
// ends before it, so the chip is always a cluster of its own start.
func (c *composer) cluster(i int) (n, w int) {
	cl, w := screen.FirstCluster(c.s[i:])
	if r, _ := utf8.DecodeRuneInString(cl); isChip(r) {
		return len(cl), textCells(c.chips[r].label)
	}
	for j, r := range cl {
		if j > 0 && isChip(r) {
			return j, textCells(cl[:j])
		}
	}
	return len(cl), w
}

// cells is the width in cells of the text from byte offset i to j, both
// on cluster boundaries.
func (c *composer) cells(i, j int) int {
	w := 0
	for i < j {
		n, cw := c.cluster(i)
		i += n
		w += cw
	}
	return w
}

// segment is a run of a visual line as the composer draws it: text, or
// the label of a chip.
type segment struct {
	text string
	chip bool
}

// segments are the runs of line l.
func (c *composer) segments(l vline) []segment {
	var out []segment
	start := l.start
	for at := l.start; at < l.end; {
		n, _ := c.cluster(at)
		if r, _ := utf8.DecodeRuneInString(c.s[at:]); isChip(r) {
			if at > start {
				out = append(out, segment{text: c.s[start:at]})
			}
			out = append(out, segment{text: c.chips[r].label, chip: true})
			start = at + n
		}
		at += n
	}
	if start < l.end {
		out = append(out, segment{text: c.s[start:l.end]})
	}
	return out
}

// message is what the composer sends: its text without the chips, and
// the images of its chips in the order they stand, each by its path. A
// chip between two spaces takes one of them with it, so that the words
// around it stay one space apart, and the text of a message with images is
// trimmed of the spaces around it.
func (c *composer) message() (string, []harness.Image) {
	var b strings.Builder
	var images []harness.Image
	skipSpace := false
	for i, r := range c.s {
		if !isChip(r) {
			if skipSpace && r == ' ' {
				skipSpace = false
				continue
			}
			skipSpace = false
			b.WriteRune(r)
			continue
		}
		if ch, ok := c.chips[r]; ok {
			images = append(images, harness.Image{Path: ch.path})
		}
		before := strings.HasSuffix(b.String(), " ")
		skipSpace = before && strings.HasPrefix(c.s[i+utf8.RuneLen(r):], " ")
	}
	text := b.String()
	if len(images) > 0 {
		text = strings.TrimSpace(text)
	}
	return text, images
}

// labels are the labels of the composer's chips, in the order they stand,
// joined by spaces: what the list of steered messages shows for a message
// of images only.
func (c *composer) labels() string {
	var out []string
	for _, r := range c.s {
		if ch, ok := c.chips[r]; ok && isChip(r) {
			out = append(out, ch.label)
		}
	}
	return strings.Join(out, " ")
}

// chipLabel is the label of the chip of the image at path (imageLabel).
func (m *Model) chipLabel(path string) string { return imageLabel(m.theme, path) }

// imageLabel is the label of an image at path, as a chip in the composer
// and as the transcript draws an image it does not draw (image.go): its
// file name, without control characters, cut to chipLabelName bytes with
// the ellipsis of theme t.
func imageLabel(t ui.Theme, path string) string {
	name := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(filepath.Base(path), ""))
	if len(name) > chipLabelName {
		name = harness.CutUTF8(name, chipLabelName) + t.Glyph(ui.GlyphEllipsis)
	}
	return ui.AI("image-chip", name)
}

// addChips inserts a chip for each path, separated by spaces, as many as
// the message takes, and says so when it took fewer than all: the same
// whether the paths came in one paste or in several.
func (m *Model) addChips(paths []string) tea.Cmd {
	for i, p := range paths {
		if m.comp.chipCount() >= harness.MaxImages {
			m.toast(ui.AI("image-limit", strconv.Itoa(harness.MaxImages)), toastNotice)
			break
		}
		if i > 0 {
			m.comp.Insert(" ")
		}
		m.comp.InsertChip(p, m.chipLabel(p))
	}
	m.dirty = true
	return m.composerChanged()
}

// maxPastedPaths bounds the words of a paste, and the copied files of
// ctrl+v, that are looked at as the paths of images: a paste of more is
// text, and no file of it is looked at. A message takes harness.MaxImages
// of them; addChips says so of the rest.
const maxPastedPaths = 64

// statWait bounds the look at the files of a paste, which runs while the
// view waits (pastedImages): a file system that does not answer, a
// network mount gone away, holds the view no longer than this, and the
// paste is text.
const statWait = 300 * time.Millisecond

// pastedImages returns the paths of a paste that is nothing but the paths
// of image files: one or more words, at most maxPastedPaths, each an
// absolute path, quoted for a shell where it needs it (shellWords), with
// an image's extension, of a regular file (not a link to one: the host
// refuses links) at most harness.MaxImagePath bytes long. The files are
// looked at only once every word has the form of such a path, and within
// statWait (regularFiles).
func pastedImages(text string) ([]string, bool) {
	words, ok := shellWords(strings.TrimSpace(text))
	if !ok || len(words) == 0 || len(words) > maxPastedPaths {
		return nil, false
	}
	for _, w := range words {
		if !imagePathForm(w) {
			return nil, false
		}
	}
	if !regularFiles(words, statWait) {
		return nil, false
	}
	return words, true
}

// regularFiles reports whether every one of paths is a regular file
// (regularFile), looked at on a goroutine of its own: false when that
// takes longer than wait. A look that does not end keeps its goroutine
// until the file system answers; the view goes on.
func regularFiles(paths []string, wait time.Duration) bool {
	done := make(chan bool, 1)
	stat := lstat
	go func() {
		for _, p := range paths {
			if fi, err := stat(p); err != nil || !fi.Mode().IsRegular() {
				done <- false
				return
			}
		}
		done <- true
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case ok := <-done:
		return ok
	case <-t.C:
		return false
	}
}

// imagePathForm reports whether p has the form of the path of an image:
// absolute, at most harness.MaxImagePath bytes, with an image's extension.
func imagePathForm(p string) bool {
	return filepath.IsAbs(p) && len(p) <= harness.MaxImagePath && imageExts[strings.ToLower(filepath.Ext(p))]
}

// regularFile reports whether p is a regular file, not following a link.
func regularFile(p string) bool {
	fi, err := lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

// lstat is os.Lstat, which a test replaces with one that does not answer.
var lstat = os.Lstat

// shellWords splits s into words as a POSIX shell does, for the forms a
// paste of paths takes: words apart by blanks and newlines, single quotes
// that keep everything, double quotes in which a backslash keeps $ ` " \
// and a newline, and a backslash outside quotes that keeps the next
// character. It reports false for a quote that is not closed or a
// backslash at the end; s is never expanded.
func shellWords(s string) ([]string, bool) {
	var words []string
	var b strings.Builder
	in := false // a word has begun, an empty one ('') among them
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n':
			if in {
				words = append(words, b.String())
				b.Reset()
				in = false
			}
		case ch == '\\':
			if i+1 >= len(s) {
				return nil, false
			}
			i++
			b.WriteByte(s[i])
			in = true
		case ch == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 1
			in = true
		case ch == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
					i++
				}
				b.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, false
			}
			in = true
		default:
			b.WriteByte(ch)
			in = true
		}
	}
	if in {
		words = append(words, b.String())
	}
	return words, true
}

// clipboardMsg is what ctrl+v read from the clipboard: the paths of the
// images to attach, or text to insert, or the notice of why neither, or
// the error of a clipboard that could not be read. draft is the
// composer's draft the ctrl+v was pressed in (composer.draft).
type clipboardMsg struct {
	paths  []string
	text   string
	notice string
	err    error
	draft  uint64
}

// pasteClipboard is ctrl+v: it reads the clipboard on a goroutine of its
// own, bounded by clipboardWait, and writes an image it holds to a file
// there (readClipboard); the result comes back as a clipboardMsg for the
// draft the key was pressed in.
func (m *Model) pasteClipboard() tea.Cmd {
	src, save := m.o.Clipboard, m.o.SaveImage
	if src == nil {
		m.toast(ui.AI("no-clipboard"), toastNotice)
		return nil
	}
	ctx, draft := m.ctx, m.comp.draft
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, clipboardWait)
		defer cancel()
		msg := readClipboard(ctx, src, save)
		msg.draft = draft
		return msg
	}
}

// readClipboard reads the clipboard in its best format (clipboard.Read):
// copied files that are all images become their paths, other copied files
// their paths as text, pasted as prefix ] pastes them; an image of a type
// the harnesses take is written with save and becomes its path; plain
// text is text; an empty clipboard, any other content, an image larger
// than a message takes and an image with nowhere to be written are
// notices.
func readClipboard(ctx context.Context, src clipboard.Source, save func(name string, data []byte) (string, error)) clipboardMsg {
	c, err := clipboard.Read(ctx, src)
	if errors.Is(err, clipboard.ErrEmpty) {
		return clipboardMsg{notice: ui.AI("clipboard-empty")}
	}
	if err != nil {
		return clipboardMsg{err: err}
	}
	if len(c.Paths) > 0 {
		// As a paste of paths is (pastedImages): at most maxPastedPaths,
		// of which the message takes what it can (addChips).
		images := len(c.Paths) <= maxPastedPaths
		for _, p := range c.Paths {
			images = images && imagePathForm(p) && regularFile(p)
		}
		if images {
			return clipboardMsg{paths: c.Paths}
		}
		if err := clipboard.Pasteable(c.Paths); err != nil {
			return clipboardMsg{err: err}
		}
		return clipboardMsg{text: clipboard.Paste(c.Paths)}
	}
	f := c.Files[0]
	ext := strings.ToLower(filepath.Ext(f.Name))
	switch {
	case ext == clipboard.Extension(textType):
		return clipboardMsg{text: string(f.Data)}
	case !imageExts[ext]:
		return clipboardMsg{notice: ui.AI("clipboard-no-image")}
	case len(f.Data) > harness.MaxImageBytes:
		return clipboardMsg{notice: ui.AI("image-too-large", strconv.Itoa(harness.MaxImageBytes>>20))}
	case save == nil:
		return clipboardMsg{notice: ui.AI("no-clipboard")}
	}
	path, err := save(f.Name, f.Data)
	if err != nil {
		return clipboardMsg{err: err}
	}
	return clipboardMsg{paths: []string{path}}
}

// textType is the type of plain text, whose extension names the file
// clipboard.Read makes of text.
var textType = "text/plain"

// pasted takes what ctrl+v read: chips for the paths, the text inserted,
// or a notice of why nothing was. The draft may have gone meanwhile, sent
// or cleared, and so may the composer (a card, the end of the
// conversation): then nothing is inserted, and nothing goes with a message
// it was not meant for.
func (m *Model) pasted(msg clipboardMsg) tea.Cmd {
	if msg.draft != m.comp.draft {
		return nil
	}
	switch {
	case msg.notice != "":
		m.toast(msg.notice, toastNotice)
		return nil
	case msg.err != nil:
		m.toast(ui.AI("clipboard-failed", msg.err.Error()), toastError)
		return nil
	}
	if m.ended || m.card != nil || m.lines.on || m.side.focused {
		// The keys went elsewhere meanwhile: nothing is edited.
		return nil
	}
	// What the clipboard gave changes the draft as typing does: a card
	// that comes now is guarded (card.guard).
	m.edited()
	return m.pasteEdit(func() tea.Cmd {
		if len(msg.paths) > 0 {
			return m.addChips(msg.paths)
		}
		m.comp.Insert(msg.text)
		m.dirty = true
		return m.composerChanged()
	})
}

// pasteEdit makes the change to the draft of a paste, or of what the
// clipboard gave, with edit: in normal mode it is one change for u to
// undo, and the cursor stays on a character; in insert mode it is part of
// what is typed there.
func (m *Model) pasteEdit(edit func() tea.Cmd) tea.Cmd {
	if !m.vim.normal {
		return edit()
	}
	before := m.comp.snap()
	cmd := edit()
	if m.comp.s != before.s {
		m.vim.pushUndo(before)
		m.comp.settle()
	}
	return cmd
}
