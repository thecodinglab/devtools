package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// Small files that start as each kind of image does; the host looks at
// nothing but the start.
var (
	pngBytes  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")
	jpegBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	gifBytes  = []byte("GIF89a\x01\x00\x01\x00")
	webpBytes = []byte("RIFF\x24\x00\x00\x00WEBPVP8 ")
)

func writeFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheHostReadsAnAttachedImageBoundedAndSniffsItsType(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		data []byte
		typ  string
	}{
		"shot.png": {pngBytes, "image/png"}, "photo.jpg": {jpegBytes, "image/jpeg"},
		"anim.gif": {gifBytes, "image/gif"}, "pic.webp": {webpBytes, "image/webp"},
		// The type is the bytes', never the name's.
		"named-wrongly.txt": {pngBytes, "image/png"},
	} {
		data, typ, err := readImage(writeFile(t, filepath.Join(dir, name), c.data))
		if err != nil || typ != c.typ || !bytes.Equal(data, c.data) {
			t.Errorf("%s: %q %q, %v; want %q", name, data, typ, err, c.typ)
		}
	}

	big := filepath.Join(dir, "big.png")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(pngBytes)
	if err := f.Truncate(21 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	fifo := filepath.Join(dir, "pipe.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.png")
	if err := os.Symlink(filepath.Join(dir, "shot.png"), link); err != nil {
		t.Fatal(err)
	}
	text := writeFile(t, filepath.Join(dir, "notes.png"), []byte("not an image at all"))
	empty := writeFile(t, filepath.Join(dir, "empty.png"), nil)
	for _, c := range []struct{ path, says string }{
		{big, "larger than 20 MiB"},
		{fifo, "not a regular file"},
		{link, "symlink"},
		{text, "not a PNG, JPEG, GIF or WebP image"},
		{empty, "not a PNG, JPEG, GIF or WebP image"},
		{dir, "not a regular file"},
		{filepath.Join(dir, "missing.png"), "cannot be read"},
		{"shot.png", "no absolute path"},
		{"/" + strings.Repeat("a", harness.MaxImagePath), "no absolute path"},
	} {
		// A fifo must not hold the read: it is opened without waiting.
		done := make(chan error, 1)
		go func() { _, _, err := readImage(c.path); done <- err }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s: %v, want an error that says %q", filepath.Base(c.path), err, c.says)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the read waited", filepath.Base(c.path))
		}
	}

	// A message is refused whole: no image of it is left out.
	shot := filepath.Join(dir, "shot.png")
	if _, err := readImages(harness.Input{Images: []harness.Image{{Path: shot}, {Path: text}}}); err == nil {
		t.Error("a message with one image that is not one was taken")
	}
	nine := make([]harness.Image, harness.MaxImages+1)
	for i := range nine {
		nine[i].Path = shot
	}
	if _, err := readImages(harness.Input{Images: nine}); err == nil {
		t.Error("a message with too many images was taken")
	}
	in := harness.Input{Text: "x", Images: []harness.Image{{Path: shot}}}
	out, err := readImages(in)
	if err != nil || out.Images[0].MediaType != "image/png" || in.Images[0].Data != nil {
		t.Fatalf("readImages = %+v, %v; the input it was given now %+v", out, err, in)
	}
}

func TestClaudeGetsTheImageInlineAndCodexByPath(t *testing.T) {
	for _, name := range []harness.Name{harness.Claude, harness.Codex} {
		t.Run(string(name), func(t *testing.T) {
			f := newFakes()
			o := options(t, f)
			o.Harness = name
			h := start(t, o)
			c := h.Conversation()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)
			photo := writeFile(t, filepath.Join(t.TempDir(), "photo.jpg"), jpegBytes)
			if _, err := c.Send(ctx, harness.Input{Text: "compare these", Images: []harness.Image{{Path: shot}, {Path: photo}}}); err != nil {
				t.Fatal(err)
			}
			driver := f.claude
			if name == harness.Codex {
				driver = f.codex
			}
			fake := driver.Started()[0]
			var sent []harness.Input
			for _, call := range fake.Calls() {
				if call.Method == "Send" {
					sent = append(sent, call.Input)
				}
			}
			// Claude's driver gets the bytes with their type, for its base64
			// block, and the path the view attached. Codex's gets the path
			// of the host's own copy of the bytes it read, for its
			// localImage, and no bytes: Codex reads the file itself, maybe
			// once a long turn has ended, and the file the view attached
			// may be another by then.
			if len(sent) != 1 || len(sent[0].Images) != 2 {
				t.Fatalf("the harness got %+v", sent)
			}
			for i, want := range []struct {
				path, typ string
				data      []byte
			}{{shot, "image/png", pngBytes}, {photo, "image/jpeg", jpegBytes}} {
				im := sent[0].Images[i]
				if name == harness.Codex {
					copied, err := os.ReadFile(im.Path)
					if filepath.Dir(filepath.Dir(im.Path)) != o.Dir.Images() || filepath.Base(im.Path) != filepath.Base(want.path) ||
						im.MediaType != want.typ || im.Data != nil || err != nil || !bytes.Equal(copied, want.data) {
						t.Errorf("image %d: %s %s %q, the copy %q (%v); want a copy of %s %s", i, im.Path, im.MediaType, im.Data, copied, err, want.path, want.typ)
					}
					continue
				}
				if im.Path != want.path || im.MediaType != want.typ || !bytes.Equal(im.Data, want.data) {
					t.Errorf("image %d: %s %s %q, want %s %s", i, im.Path, im.MediaType, im.Data, want.path, want.typ)
				}
			}

			// A file that is no image is refused before the harness sees
			// the message, with an error the view shows.
			text := writeFile(t, filepath.Join(t.TempDir(), "notes.txt"), []byte("plain words"))
			_, err := c.Send(ctx, harness.Input{Text: "and this", Images: []harness.Image{{Path: text}}})
			if err == nil || !strings.Contains(err.Error(), `"notes.txt" is not a PNG, JPEG, GIF or WebP image`) {
				t.Fatalf("a text file as an image: %v", err)
			}
			n := 0
			for _, call := range fake.Calls() {
				if call.Method == "Send" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("the refused message reached the harness: %d sends", n)
			}
		})
	}
}

func TestAnImageSentOverTheEndpointIsReadByTheHost(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	cl := dial(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)
	if _, err := cl.Send(ctx, harness.Input{Text: "over the wire", Images: []harness.Image{{Path: shot}}}); err != nil {
		t.Fatal(err)
	}
	var sent []harness.Input
	for _, call := range f.claude.Started()[0].Calls() {
		if call.Method == harness.CallSend {
			sent = append(sent, call.Input)
		}
	}
	if len(sent) != 1 || len(sent[0].Images) != 1 || sent[0].Images[0].Path != shot ||
		sent[0].Images[0].MediaType != "image/png" || !bytes.Equal(sent[0].Images[0].Data, pngBytes) {
		t.Fatalf("the harness got %+v", sent)
	}
	// An image the host refuses is the error of the remote's Send.
	text := writeFile(t, filepath.Join(t.TempDir(), "notes.png"), []byte("words"))
	if _, err := cl.Send(ctx, harness.Input{Text: "x", Images: []harness.Image{{Path: text}}}); err == nil || !strings.Contains(err.Error(), "is not a PNG, JPEG, GIF or WebP image") {
		t.Fatalf("a text file over the wire: %v", err)
	}
}

func TestCodexReadsTheImageTheHostCheckedNotWhatThePathHoldsLater(t *testing.T) {
	f := newFakes()
	o := options(t, f)
	o.Harness = harness.Codex
	h := start(t, o)
	c := h.Conversation()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	codex := lastFake(t, f.codex)
	ref, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	codex.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	// The message waits behind the turn, and the file at the path the
	// view attached becomes a link to a fifo meanwhile.
	shot := writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)
	if _, err := c.Send(ctx, harness.Input{Text: "queued", Images: []harness.Image{{Path: shot}}}); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(shot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fifo, shot); err != nil {
		t.Fatal(err)
	}
	var got []harness.Image
	for _, call := range codex.Calls() {
		if call.Method == harness.CallSend && call.Input.Text == "queued" {
			got = call.Input.Images
		}
	}
	if len(got) != 1 || got[0].Path == shot {
		t.Fatalf("codex got %+v; want the host's copy", got)
	}
	data, typ, err := readImage(got[0].Path)
	if err != nil || typ != "image/png" || !bytes.Equal(data, pngBytes) {
		t.Fatalf("the copy codex reads holds %q %q, %v", data, typ, err)
	}
	if fi, err := os.Stat(got[0].Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the copy: %v, %v; want a file of mode 0600", fi, err)
	}
}

func TestTheImagesOfQueuedMessagesAreBoundedTogether(t *testing.T) {
	f := newFakes()
	h := start(t, options(t, f))
	c := h.Conversation()
	sub := c.Subscribe()
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	claude := lastFake(t, f.claude)
	// Room for the images of two messages of one image each: a test does
	// not write 256 MiB of them.
	h.do(ctx, func() { h.imageMax = 2 * int64(len(pngBytes)) })
	ref, err := c.Send(ctx, harness.Input{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnStarted}})
	img := []harness.Image{{Path: writeFile(t, filepath.Join(t.TempDir(), "shot.png"), pngBytes)}}
	var queued []harness.TurnRef
	for _, text := range []string{"one", "two"} {
		r, err := c.Send(ctx, harness.Input{Text: text, Images: img})
		if err != nil {
			t.Fatal(err)
		}
		queued = append(queued, r)
	}
	next(t, sub, "the queue", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 2 })
	// Claude's driver holds the bytes of both until the turn ends: a
	// third is refused, the turn going on, and text alone is not.
	if _, err := c.Send(ctx, harness.Input{Text: "three", Images: img}); err == nil || !strings.Contains(err.Error(), "images already") {
		t.Fatalf("a third message of images: %v", err)
	}
	if _, err := c.Send(ctx, harness.Input{Text: "words only"}); err != nil {
		t.Fatal(err)
	}
	// Once the first of them has left the queue, its turn started, there
	// is room again.
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t1", Ref: ref, Phase: harness.TurnEnded, Status: harness.TurnOK}})
	claude.Push(harness.Event{Turn: &harness.Turn{ID: "t2", Ref: queued[0], Phase: harness.TurnStarted}})
	next(t, sub, "the queue without the first", func(ev conv.Event) bool { return ev.Kind == conv.KindQueue && len(ev.Queue) == 2 })
	if _, err := c.Send(ctx, harness.Input{Text: "three", Images: img}); err != nil {
		t.Fatalf("a message of images once one had left the queue: %v", err)
	}
	// A message refused for its images leaves no count behind.
	var sending int64
	h.do(ctx, func() { sending = h.sendingImages })
	if sending != 0 {
		t.Fatalf("%d bytes still counted as on their way", sending)
	}
}
