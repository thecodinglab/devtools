package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The images a view takes from the clipboard (ctrl+v in the composer,
// section 8 of docs/ai-plan.md) become files, since a message attaches an
// image by its path: <root>/images/<16 hex>/<name>, each in a directory of
// its own as the window's pasted files are (server/drop.go), so that two
// images named clipboard.png never meet. The directories are 0700 and the
// files 0600: a screenshot may show anything.
//
// The host writes its copies of the images of a message for Codex there
// too (host/images.go): Codex reads an image by its path when its turn
// starts, and gets the bytes the host read and checked as the message was
// sent, not what the path the view attached may hold by then.
//
// An image is read when the message that attaches it is sent; it stays
// for ImageLife, which covers a message written slowly or queued behind a
// long turn, and SaveImage removes the older ones as it writes a new one.
// Only directories with the name of an image are ever removed.

// ImageLife is how long an image the view wrote stays: as long as a
// pasted file of the window (server.DropLife).
const ImageLife = 12 * time.Hour

// maxImageName bounds the name of an image file, in bytes, as file
// systems bound a name.
const maxImageName = 255

// Images returns <root>/images, the directory of the images a view took
// from the clipboard and of the host's copies for Codex.
func (d Dir) Images() string { return filepath.Join(d.root, "images") }

// SaveImage writes data as the file name in a new directory of its own
// under Images, and returns the file's path. name must be a plain file
// name (no slash, not "." or "..", at most 255 bytes). The file is made
// exclusively, mode 0600; a write that fails leaves nothing behind. The
// images written before ImageLife ago are removed first.
func (d Dir) SaveImage(name string, data []byte) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || len(name) > maxImageName {
		return "", fmt.Errorf("store: %q cannot name an image", name)
	}
	if d.root == "" || !filepath.IsAbs(d.root) {
		return "", fmt.Errorf("store: the state directory %q is not an absolute path", d.root)
	}
	base := d.Images()
	if err := ownDir(base); err != nil {
		return "", err
	}
	pruneImages(base, time.Now().Add(-ImageLife))
	var b [8]byte
	rand.Read(b[:]) // never fails (crypto/rand)
	dir := filepath.Join(base, hex.EncodeToString(b[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = f.Write(data)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("store: %w", err)
	}
	return path, nil
}

// pruneImages removes the image directories under base last changed
// before cut. It looks at the first maxScan entries only, and touches only
// directories, not links, whose name is that of an image's directory.
func pruneImages(base string, cut time.Time) {
	f, err := openDir(base)
	if err != nil {
		return
	}
	entries, _ := f.ReadDir(maxScan)
	f.Close()
	for _, e := range entries {
		if !e.IsDir() || !isImageDir(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().Before(cut) {
			os.RemoveAll(filepath.Join(base, e.Name()))
		}
	}
}

// isImageDir reports whether name is that of an image's directory:
// sixteen hex digits.
func isImageDir(name string) bool {
	if len(name) != 16 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}
