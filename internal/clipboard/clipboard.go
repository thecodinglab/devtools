// Package clipboard turns what the clipboard of the window's machine holds
// into files to paste: the files that were copied, or one file of the best
// format it offers (pasting the clipboard as files, proto/drop.go). Which
// format is the best: copied files, then an image, then any other content
// of a binary format (a PDF), then plain text, then rich text (HTML, RTF)
// when there is no plain text. Reading the clipboard is the system's
// (platform.Clipboard); this package chooses and names.
package clipboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"devtools/internal/platform"
	"devtools/internal/proto"
)

// Source is a clipboard: platform.Clipboard, or a fake in a test.
type Source interface {
	Types(ctx context.Context) ([]string, error)
	Read(ctx context.Context, typ string, max int64) ([]byte, error)
}

// File is a file to send: its name and content.
type File struct {
	Name string
	Data []byte
}

// Content is what the clipboard holds: Paths, the copied files of this
// machine, absolute; or Files, one file made of the clipboard's content.
type Content struct {
	Paths []string
	Files []File
}

// Errors of Read and Load.
var (
	ErrEmpty    = errors.New("the clipboard is empty")
	ErrTooLarge = fmt.Errorf("the clipboard holds more than %d MiB", proto.MaxDrop>>20)
	ErrTooMany  = fmt.Errorf("more than %d files are copied", proto.MaxDropFiles)
)

// FolderError: a copied path is a folder, which is not pasted.
type FolderError struct{ Name string }

func (e FolderError) Error() string { return e.Name + " is a folder" }

// NotFileError: a copied path is neither a file nor a folder of this
// machine (a device, a file of another host).
type NotFileError struct{ Name string }

func (e NotFileError) Error() string { return e.Name + " is not a file here" }

// Read reads the clipboard in its best format (the package comment).
// Copied files come back as Paths, unread: the caller pastes them as they
// are on this machine, or Loads them to send them elsewhere.
func Read(ctx context.Context, src Source) (Content, error) {
	types, err := src.Types(ctx)
	if err != nil {
		return Content{}, err
	}
	typ, files := Choose(types)
	if typ == "" {
		return Content{}, ErrEmpty
	}
	data, err := read(ctx, src, typ)
	if err != nil {
		return Content{}, err
	}
	if files {
		paths, err := ParseURIList(data)
		if err == nil && len(paths) > 0 {
			return Content{Paths: paths}, nil
		}
		// a list of links that are not files here (a browser's): the
		// clipboard's other formats are tried, else the list is the error
		if typ, _ = Choose(withoutFileLists(types)); typ == "" {
			if err == nil {
				err = ErrEmpty
			}
			return Content{}, err
		}
		if data, err = read(ctx, src, typ); err != nil {
			return Content{}, err
		}
	}
	if len(data) == 0 {
		return Content{}, ErrEmpty
	}
	return Content{Files: []File{{Name: "clipboard" + Extension(typ), Data: data}}}, nil
}

// read reads the clipboard in typ, at most proto.MaxDrop bytes.
func read(ctx context.Context, src Source, typ string) ([]byte, error) {
	data, err := src.Read(ctx, typ, proto.MaxDrop)
	if errors.Is(err, platform.ErrClipboardTooLarge) {
		return nil, ErrTooLarge
	}
	return data, err
}

// fileLists are the types that list copied files.
var fileLists = []string{"text/uri-list", "x-special/gnome-copied-files"}

// withoutFileLists is types without the lists of copied files.
func withoutFileLists(types []string) []string {
	var out []string
	for _, t := range types {
		if t != fileLists[0] && t != fileLists[1] {
			out = append(out, t)
		}
	}
	return out
}

// Image types the coding agents take, in the order they are preferred.
var imageTypes = []string{"image/png", "image/jpeg", "image/webp", "image/gif"}

// Plain text in the names of Wayland, X11 and macOS, preferred first.
var textTypes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "STRING", "TEXT"}

// Rich text, taken when there is no plain text.
var richTypes = []string{"text/html", "text/rtf", "application/rtf"}

// Choose picks the type to read among types: files reports that it is a
// list of copied files (text/uri-list, or GNOME's own list); "" when none
// of the types is content (the clipboard is empty, or holds only the
// bookkeeping of a program).
func Choose(types []string) (typ string, files bool) {
	has := map[string]bool{}
	for _, t := range types {
		has[t] = true
	}
	for _, t := range fileLists {
		if has[t] {
			return t, true
		}
	}
	for _, t := range imageTypes {
		if has[t] {
			return t, false
		}
	}
	for _, t := range types {
		if major, _, _ := strings.Cut(t, "/"); major == "image" {
			return t, false
		}
	}
	for _, t := range types {
		if binaryContent(t) {
			return t, false
		}
	}
	for _, t := range append(textTypes, richTypes...) {
		if has[t] {
			return t, false
		}
	}
	return "", false
}

// binaryContent reports whether t is the MIME type of content that is
// neither text nor an image: a document, a sound, a film, a font. The
// private formats of programs (application/x-…, the portal's
// application/vnd.portal.…) are their bookkeeping, not content.
func binaryContent(t string) bool {
	major, minor, ok := strings.Cut(mediaType(t), "/")
	if !ok || minor == "" {
		return false
	}
	switch major {
	case "audio", "video", "font", "model":
		return true
	case "application":
		return !strings.HasPrefix(minor, "x-") && !strings.HasPrefix(minor, "vnd.portal.") && minor != "rtf"
	}
	return false
}

// mediaType is t without its parameters, in lower case.
func mediaType(t string) string {
	t, _, _ = strings.Cut(t, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

// extensions are the file name extensions of the types the clipboard
// offers most, so that the name does not depend on the system's tables.
var extensions = map[string]string{
	"image/png":       ".png",
	"image/jpeg":      ".jpg",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"image/bmp":       ".bmp",
	"image/tiff":      ".tiff",
	"image/heic":      ".heic",
	"image/svg+xml":   ".svg",
	"application/pdf": ".pdf",
	"text/html":       ".html",
	"text/rtf":        ".rtf",
	"application/rtf": ".rtf",
	"text/plain":      ".txt",
	"utf8_string":     ".txt",
	"string":          ".txt",
	"text":            ".txt",
}

// Extension is the file name extension of a type, ".bin" for one that is
// not known.
func Extension(typ string) string {
	t := mediaType(typ)
	if e, ok := extensions[t]; ok {
		return e
	}
	if es, err := mime.ExtensionsByType(t); err == nil && len(es) > 0 {
		return es[0]
	}
	return ".bin"
}

// ParseURIList reads a list of copied files: text/uri-list (RFC 2483), or
// GNOME's list, whose first line says copy or cut. Every entry must be a
// file:// URL of this machine.
func ParseURIList(data []byte) ([]string, error) {
	var paths []string
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || (i == 0 && (line == "copy" || line == "cut")) {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || !filepath.IsAbs(u.Path) {
			return nil, NotFileError{Name: printable(line)}
		}
		paths = append(paths, filepath.Clean(u.Path))
	}
	return paths, nil
}

// Load reads copied files to send them: each must be a file (a link to one
// counts), at most proto.MaxDropFiles of them with at most proto.MaxDrop
// bytes together. Their names are their base names made fit for a drop:
// control characters become "_", a name that is there already gets "-2",
// "-3" before its extension.
func Load(paths []string) ([]File, error) {
	if len(paths) > proto.MaxDropFiles {
		return nil, ErrTooMany
	}
	var total int64
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, NotFileError{Name: printable(filepath.Base(p))}
		}
		if fi.IsDir() {
			return nil, FolderError{Name: printable(filepath.Base(p))}
		}
		if !fi.Mode().IsRegular() {
			return nil, NotFileError{Name: printable(filepath.Base(p))}
		}
		total += fi.Size()
		if total > proto.MaxDrop {
			return nil, ErrTooLarge
		}
	}
	files := make([]File, 0, len(paths))
	used := map[string]bool{} // in lower case: a file system of macOS tells no case apart
	for _, p := range paths {
		data, err := readAtMost(p, proto.MaxDrop-sum(files))
		if err != nil {
			return nil, err
		}
		name := unique(FileName(filepath.Base(p)), used)
		used[strings.ToLower(name)] = true
		files = append(files, File{Name: name, Data: data})
	}
	return files, nil
}

func sum(files []File) int64 {
	var n int64
	for _, f := range files {
		n += int64(len(f.Data))
	}
	return n
}

// readAtMost reads the file at path, which must not have grown past max
// since it was looked at. It is opened without waiting, so that a pipe put
// in its place meanwhile does not hold the window, and must still be a
// file once open.
func readAtMost(path string, max int64) ([]byte, error) {
	notFile := NotFileError{Name: printable(filepath.Base(path))}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, notFile
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, notFile
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, ErrTooLarge
	}
	return data, nil
}

// FileName is name made fit for a file of a drop: valid UTF-8 without
// control characters or slashes, at most proto.MaxDropName bytes, never
// "." or "..".
func FileName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(name, "_") {
		if r == '/' || r < 0x20 || (r >= 0x7f && r < 0xa0) || r == '\u2028' || r == '\u2029' {
			r = '_'
		}
		b.WriteRune(r)
	}
	name = b.String()
	if name == "" || name == "." || name == ".." {
		name = "file"
	}
	return cutName(name, proto.MaxDropName)
}

// cutName cuts name to at most n bytes at a rune boundary, keeping its
// extension when that is short.
func cutName(name string, n int) string {
	if len(name) <= n {
		return name
	}
	if n <= 0 {
		return ""
	}
	ext := shortExt(name)
	if len(ext) >= n {
		ext = ""
	}
	stem := name[:len(name)-len(ext)]
	k := n - len(ext)
	for k > 0 && !utf8.RuneStart(stem[k]) {
		k--
	}
	return stem[:k] + ext
}

// shortExt is the extension of name when it is at most 16 bytes and not
// the whole name, else "".
func shortExt(name string) string {
	ext := filepath.Ext(name)
	if len(ext) > 16 || ext == name {
		return ""
	}
	return ext
}

// unique is name, or name with "-2", "-3"… before its extension when used
// (in lower case) has it.
func unique(name string, used map[string]bool) string {
	if !used[strings.ToLower(name)] {
		return name
	}
	ext := shortExt(name)
	stem := name[:len(name)-len(ext)]
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("-%d", i)
		c := cutName(stem, proto.MaxDropName-len(suffix)-len(ext)) + suffix + ext
		if !used[strings.ToLower(c)] {
			return c
		}
	}
}

// printable is s for a message: its control characters left out, at most
// 64 bytes.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	return cutName(s, 64)
}

// ShellQuote quotes s for a POSIX shell when it has a character outside
// the ones that never need it.
func ShellQuote(s string) string {
	safe := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-./+,:@%=", r)
	}
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !safe(r) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Paste is the text that pastes paths: each quoted for a shell where it
// needs it, separated by spaces.
func Paste(paths []string) string {
	q := make([]string, len(paths))
	for i, p := range paths {
		q[i] = ShellQuote(p)
	}
	return strings.Join(q, " ")
}

// UnpasteableError: a copied path cannot be pasted as text: it is not
// UTF-8, or it holds a control character, which a terminal would take as
// a key or an escape.
type UnpasteableError struct{ Name string }

func (e UnpasteableError) Error() string { return e.Name + " has a name that cannot be pasted" }

// Pasteable checks that every path survives a paste as it is.
func Pasteable(paths []string) error {
	for _, p := range paths {
		ok := utf8.ValidString(p)
		for _, r := range p {
			if r < 0x20 || (r >= 0x7f && r < 0xa0) || r == '\u2028' || r == '\u2029' {
				ok = false
			}
		}
		if !ok {
			return UnpasteableError{Name: printable(filepath.Base(p))}
		}
	}
	return nil
}
