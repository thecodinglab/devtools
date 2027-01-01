package host

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// The images of a message (section 8 of docs/ai-plan.md, "Composer";
// section 9, "Bounded reads"). A view attaches an image by its path, in
// process or over the wire (wire.Send carries paths only), and the host
// reads every one of them before the message goes to the harness: the
// drivers read no files (import rule 15). Claude gets the bytes inline as
// base64. Codex gets a localImage, a path it reads itself, perhaps only
// once a long turn has ended: so not the path the view attached, whose
// file may be another by then, but that of a copy of the bytes the host
// read and checked, which the host writes as a view writes an image from
// the clipboard (store.Dir.SaveImage: a file 0600 of its own directory,
// removed after store.ImageLife), and the message holds no bytes from
// then on (imagesFor). Both get the media type the host sniffed, so a file
// that is no image never reaches either.
//
// A message queued behind a running turn is held by the driver, bytes and
// all for Claude, until the turn ends, and a turn may run for hours: the
// bytes the host holds for messages, those of the calls of Send in
// progress and of the queued messages, are bounded together by
// queuedImageMax (reserveImages), and a message with images past it is
// refused with an error the view toasts. The bound is the owner's count:
// a message a driver holds that the queue does not list (one steered or
// sent now while a turn/start is in flight, which is held only until that
// turn has started) and the messages a switch hands over are not counted
// against it, and the bytes of a Send read before the count is asked,
// MaxImages files of at most MaxImageBytes each, are above it too.

// queuedImageMax bounds the bytes of the images of the messages on their
// way and queued (reserveImages): above the 160 MiB one message may hold,
// so that one message of the most images may wait behind a turn.
const queuedImageMax = 256 << 20

// sniffLen is how many bytes of the start of a file tell its type.
const sniffLen = 12

// readImages returns in with the bytes and the media type of each of its
// images filled in from its Path (readImage). A message with more than
// harness.MaxImages images, an image without an absolute path, and any
// image readImage refuses fail the whole message: it is never sent with
// some of its images left out. in itself is not changed.
func readImages(in harness.Input) (harness.Input, error) {
	if len(in.Images) == 0 {
		return in, nil
	}
	if len(in.Images) > harness.MaxImages {
		return in, fmt.Errorf("a message takes at most %d images", harness.MaxImages)
	}
	images := make([]harness.Image, len(in.Images))
	for i, im := range in.Images {
		data, typ, err := readImage(im.Path)
		if err != nil {
			return in, err
		}
		images[i] = harness.Image{Path: im.Path, MediaType: typ, Data: data}
	}
	in.Images = images
	return in, nil
}

// imageBytes is the number of bytes of the images that in holds.
func imageBytes(in harness.Input) int64 {
	var n int64
	for _, im := range in.Images {
		n += int64(len(im.Data))
	}
	return n
}

// reserveImages counts n bytes of images for a call of Send on its way,
// unless they and those counted already would be more than h.imageMax,
// and reports whether it did. The queued messages that are no longer in
// the queue, whose turn has started or which were dropped, are forgotten
// here. Owner goroutine.
func (h *Host) reserveImages(n int64) bool {
	if n == 0 {
		return true
	}
	held := h.sendingImages
	for ref, b := range h.queuedImages {
		if !slices.ContainsFunc(h.st.Queue, func(q conv.Queued) bool { return q.Ref == ref }) {
			delete(h.queuedImages, ref)
			continue
		}
		held += b
	}
	if held+n > h.imageMax {
		return false
	}
	h.sendingImages += n
	return true
}

// noteQueuedImages counts the bytes of the images of in, queued under
// ref, until ref leaves the queue. Owner goroutine.
func (h *Host) noteQueuedImages(ref harness.TurnRef, in harness.Input) {
	n := imageBytes(in)
	if n == 0 {
		delete(h.queuedImages, ref)
		return
	}
	if h.queuedImages == nil {
		h.queuedImages = map[harness.TurnRef]int64{}
	}
	h.queuedImages[ref] = n
}

// imagesFor returns in as the harness name takes its images: for Codex
// each image the copy the host writes of its bytes (store.Dir.SaveImage),
// by the copy's path and without the bytes, and for Claude each image with
// its bytes, read again from its path (readImage) when in holds none, as
// a message Codex held does when a switch hands it to Claude. An image
// that cannot be written or read again fails the whole message. in itself
// is not changed.
func (h *Host) imagesFor(name harness.Name, in harness.Input) (harness.Input, error) {
	if len(in.Images) == 0 {
		return in, nil
	}
	images := make([]harness.Image, len(in.Images))
	for i, im := range in.Images {
		switch {
		case name == harness.Codex && im.Data != nil:
			p, err := h.dir.SaveImage(filepath.Base(im.Path), im.Data)
			if err != nil {
				return in, fmt.Errorf("the image %q cannot be kept for codex: %w", filepath.Base(im.Path), err)
			}
			im = harness.Image{Path: p, MediaType: im.MediaType}
		case name != harness.Codex && im.Data == nil:
			data, typ, err := readImage(im.Path)
			if err != nil {
				return in, err
			}
			im = harness.Image{Path: im.Path, MediaType: typ, Data: data}
		}
		images[i] = im
	}
	in.Images = images
	return in, nil
}

// readImage reads the image at path, an absolute path of at most
// harness.MaxImagePath bytes, and sniffs its media type. The file is opened
// without following a symlink in its last element and without waiting
// (O_NOFOLLOW, O_NONBLOCK), so that neither a link nor a fifo put in an
// image's place leads the host elsewhere or holds it; what it opened must
// be a regular file of at most harness.MaxImageBytes, checked on the
// descriptor and again by the read, which takes at most one byte more.
// Its first bytes must be those of a PNG, JPEG, GIF or WebP image
// (sniffImage). A file that is not there is conv.ErrNoImage.
func readImage(path string) ([]byte, string, error) {
	name := filepath.Base(path)
	if path == "" || !filepath.IsAbs(path) || len(path) > harness.MaxImagePath {
		return nil, "", fmt.Errorf("the image %q has no absolute path", name)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, "", fmt.Errorf("the image %q is a symlink, not a file", name)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("the image %q cannot be read: %w", name, conv.ErrNoImage)
	}
	if err != nil {
		return nil, "", fmt.Errorf("the image %q cannot be read: %w", name, unwrapPath(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("the image %q cannot be read: %w", name, unwrapPath(err))
	}
	if !fi.Mode().IsRegular() {
		return nil, "", fmt.Errorf("the image %q is not a regular file", name)
	}
	tooLarge := fmt.Errorf("the image %q is larger than %d MiB", name, harness.MaxImageBytes>>20)
	if fi.Size() > harness.MaxImageBytes {
		return nil, "", tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, harness.MaxImageBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("the image %q cannot be read: %w", name, unwrapPath(err))
	}
	if len(data) > harness.MaxImageBytes {
		return nil, "", tooLarge
	}
	typ := sniffImage(data)
	if typ == "" {
		return nil, "", fmt.Errorf("%q is not a PNG, JPEG, GIF or WebP image", name)
	}
	return data, typ, nil
}

// unwrapPath is the cause of a *os.PathError, whose own text repeats the
// path the message names already.
func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// sniffImage returns the media type of an image by the magic bytes at its
// start: image/png, image/jpeg, image/gif or image/webp, and "" for
// anything else. The harnesses take these four; net/http's sniffing is
// not used, since net/http is reserved for one package of devtools.
func sniffImage(data []byte) string {
	head := data[:min(len(data), sniffLen)]
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case len(head) == sniffLen && bytes.HasPrefix(head, []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}
