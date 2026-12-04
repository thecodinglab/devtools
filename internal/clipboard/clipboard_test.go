package clipboard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"devtools/internal/platform"
	"devtools/internal/proto"
)

func TestChooseTakesFilesThenAnImageThenOtherContentThenText(t *testing.T) {
	for _, c := range []struct {
		name  string
		types []string
		typ   string
		files bool
	}{
		{"empty", nil, "", false},
		{"only bookkeeping", []string{"TARGETS", "TIMESTAMP", "SAVE_TARGETS", "chromium/x-web-custom-data", "application/x-kde-onlyReplaceEmpty"}, "", false},
		{"files from a file manager", []string{"x-special/gnome-copied-files", "text/uri-list", "text/plain;charset=utf-8", "image/png"}, "text/uri-list", true},
		{"files of GNOME alone", []string{"x-special/gnome-copied-files", "UTF8_STRING"}, "x-special/gnome-copied-files", true},
		{"a screenshot", []string{"image/png"}, "image/png", false},
		{"an image of a browser", []string{"text/html", "image/png", "text/_moz_htmlinfo"}, "image/png", false},
		{"png before jpeg", []string{"image/jpeg", "image/png"}, "image/png", false},
		{"another image", []string{"image/bmp", "text/plain"}, "image/bmp", false},
		{"a pdf", []string{"application/pdf", "text/plain"}, "application/pdf", false},
		{"private formats are not content", []string{"application/x-qt-image", "application/vnd.portal.filetransfer", "UTF8_STRING"}, "UTF8_STRING", false},
		{"text of Wayland", []string{"text/html", "text/plain;charset=utf-8", "text/plain", "UTF8_STRING"}, "text/plain;charset=utf-8", false},
		{"text of X11", []string{"TARGETS", "STRING", "UTF8_STRING"}, "UTF8_STRING", false},
		{"html without plain text", []string{"text/html"}, "text/html", false},
		{"rtf without plain text", []string{"text/rtf"}, "text/rtf", false},
	} {
		typ, files := Choose(c.types)
		if typ != c.typ || files != c.files {
			t.Errorf("%s: Choose(%q) = %q %t, want %q %t", c.name, c.types, typ, files, c.typ, c.files)
		}
	}
}

func TestExtension(t *testing.T) {
	for typ, want := range map[string]string{
		"image/png": ".png", "image/jpeg": ".jpg", "application/pdf": ".pdf", "text/html": ".html",
		"text/plain;charset=utf-8": ".txt", "UTF8_STRING": ".txt", "STRING": ".txt", "IMAGE/PNG": ".png",
		"application/x-unknown-thing": ".bin",
	} {
		if got := Extension(typ); got != want {
			t.Errorf("Extension(%q) = %q, want %q", typ, got, want)
		}
	}
}

// fake is a clipboard of a test.
type fake struct {
	types []string
	data  map[string][]byte
	err   error
}

func (f fake) Types(context.Context) ([]string, error) { return f.types, f.err }

func (f fake) Read(_ context.Context, typ string, max int64) ([]byte, error) {
	d, ok := f.data[typ]
	if !ok {
		return nil, errors.New("no " + typ)
	}
	if int64(len(d)) > max {
		return nil, platform.ErrClipboardTooLarge
	}
	return d, nil
}

func TestReadNamesTheContentByItsType(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n")
	c, err := Read(context.Background(), fake{types: []string{"text/html", "image/png"}, data: map[string][]byte{"image/png": png}})
	if err != nil || len(c.Files) != 1 || c.Paths != nil {
		t.Fatalf("Read = %+v, %v", c, err)
	}
	if c.Files[0].Name != "clipboard.png" || !bytes.Equal(c.Files[0].Data, png) {
		t.Fatalf("file %q with %q", c.Files[0].Name, c.Files[0].Data)
	}

	c, err = Read(context.Background(), fake{types: []string{"UTF8_STRING"}, data: map[string][]byte{"UTF8_STRING": []byte("a log")}})
	if err != nil || c.Files[0].Name != "clipboard.txt" {
		t.Fatalf("text: %+v, %v", c, err)
	}
}

func TestReadGivesCopiedFilesAsPaths(t *testing.T) {
	list := "# copied\r\nfile:///home/u/a%20b.png\r\nfile://localhost/tmp/c.txt\r\n"
	c, err := Read(context.Background(), fake{types: []string{"text/uri-list", "image/png"}, data: map[string][]byte{"text/uri-list": []byte(list)}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/home/u/a b.png", "/tmp/c.txt"}; !slices.Equal(c.Paths, want) || c.Files != nil {
		t.Fatalf("paths %q files %v, want %q", c.Paths, c.Files, want)
	}
}

func TestReadErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := Read(ctx, fake{}); !errors.Is(err, ErrEmpty) {
		t.Errorf("no types: %v", err)
	}
	if _, err := Read(ctx, fake{types: []string{"TARGETS"}}); !errors.Is(err, ErrEmpty) {
		t.Errorf("only bookkeeping: %v", err)
	}
	if _, err := Read(ctx, fake{types: []string{"text/plain"}, data: map[string][]byte{"text/plain": nil}}); !errors.Is(err, ErrEmpty) {
		t.Errorf("empty text: %v", err)
	}
	big := make([]byte, proto.MaxDrop+1)
	if _, err := Read(ctx, fake{types: []string{"image/png"}, data: map[string][]byte{"image/png": big}}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	boom := errors.New("wl-paste: cannot connect")
	if _, err := Read(ctx, fake{err: boom}); !errors.Is(err, boom) {
		t.Errorf("failing source: %v", err)
	}
	var nf NotFileError
	if _, err := Read(ctx, fake{types: []string{"text/uri-list"}, data: map[string][]byte{"text/uri-list": []byte("sftp://host/a.png")}}); !errors.As(err, &nf) {
		t.Errorf("remote file: %v", err)
	}
}

func TestParseURIList(t *testing.T) {
	got, err := ParseURIList([]byte("copy\nfile:///a/b.png\nfile:///c/d%C3%BC.txt"))
	if err != nil || !slices.Equal(got, []string{"/a/b.png", "/c/dü.txt"}) {
		t.Fatalf("GNOME list: %q, %v", got, err)
	}
	for _, bad := range []string{"https://example.com/a.png", "file://otherhost/a.png", "relative/path", "file:relative"} {
		if _, err := ParseURIList([]byte(bad)); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadReadsFilesAndMakesTheirNamesUnique(t *testing.T) {
	d1, d2 := t.TempDir(), t.TempDir()
	a := write(t, filepath.Join(d1, "shot.png"), "one")
	b := write(t, filepath.Join(d2, "shot.png"), "two")
	c := write(t, filepath.Join(d2, "notes"), "three")
	link := filepath.Join(d2, "link.txt")
	if err := os.Symlink(c, link); err != nil {
		t.Fatal(err)
	}
	files, err := Load([]string{a, b, c, link})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Name+"="+string(f.Data))
	}
	if want := []string{"shot.png=one", "shot-2.png=two", "notes=three", "link.txt=three"}; !slices.Equal(got, want) {
		t.Fatalf("Load = %q, want %q", got, want)
	}
}

func TestLoadRefusesFoldersAndTooMuch(t *testing.T) {
	dir := t.TempDir()
	var fe FolderError
	if _, err := Load([]string{dir}); !errors.As(err, &fe) || fe.Name != filepath.Base(dir) {
		t.Errorf("a folder: %v", err)
	}
	var nf NotFileError
	if _, err := Load([]string{filepath.Join(dir, "missing")}); !errors.As(err, &nf) {
		t.Errorf("a missing file: %v", err)
	}
	if _, err := Load(make([]string, proto.MaxDropFiles+1)); !errors.Is(err, ErrTooMany) {
		t.Errorf("too many: %v", err)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, proto.MaxDrop/2+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load([]string{big, big}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large together: %v", err)
	}
}

func TestFileNameIsFitForADrop(t *testing.T) {
	long := strings.Repeat("ü", 200) + ".png"
	for in, want := range map[string]string{
		"shot.png":         "shot.png",
		"a b.png":          "a b.png",
		"esc\x1b[201~.txt": "esc_[201~.txt",
		"nl\n .txt":        "nl__.txt",
		"bad\xff.txt":      "bad_.txt",
		"":                 "file",
		"..":               "file",
		long:               strings.Repeat("ü", 125) + ".png",
	} {
		if got := FileName(in); got != want {
			t.Errorf("FileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuoteAndPaste(t *testing.T) {
	for in, want := range map[string]string{
		"/run/user/1000/devtools/paste/ab/clipboard.png": "/run/user/1000/devtools/paste/ab/clipboard.png",
		"/tmp/a b.png":   "'/tmp/a b.png'",
		"/tmp/it's.png":  `'/tmp/it'\''s.png'`,
		"/tmp/$HOME.png": "'/tmp/$HOME.png'",
		"/tmp/ü.png":     "'/tmp/ü.png'",
		"":               "''",
		"/a,b:c@d%e=f+g": "/a,b:c@d%e=f+g",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	if got := Paste([]string{"/a.png", "/b c.png"}); got != "/a.png '/b c.png'" {
		t.Errorf("Paste = %s", got)
	}
}

func TestALinkListThatIsNotFilesGivesWayToTheOtherFormats(t *testing.T) {
	png := []byte("\x89PNG")
	src := fake{types: []string{"text/uri-list", "image/png"}, data: map[string][]byte{
		"text/uri-list": []byte("https://example.com/cat.png"), "image/png": png}}
	c, err := Read(context.Background(), src)
	if err != nil || len(c.Files) != 1 || c.Files[0].Name != "clipboard.png" {
		t.Fatalf("Read = %+v, %v; want the image", c, err)
	}
	src = fake{types: []string{"text/uri-list", "UTF8_STRING"}, data: map[string][]byte{
		"text/uri-list": []byte("https://example.com/"), "UTF8_STRING": []byte("https://example.com/")}}
	if c, err = Read(context.Background(), src); err != nil || c.Files[0].Name != "clipboard.txt" {
		t.Fatalf("Read = %+v, %v; want the text", c, err)
	}
	var nf NotFileError
	src = fake{types: []string{"text/uri-list"}, data: map[string][]byte{"text/uri-list": []byte("https://example.com/")}}
	if _, err = Read(context.Background(), src); !errors.As(err, &nf) {
		t.Fatalf("a link list alone: %v", err)
	}
}

func TestLongNamesAndNamesThatDifferInCaseOnlyStayApart(t *testing.T) {
	d1, d2, d3 := t.TempDir(), t.TempDir(), t.TempDir()
	long := "a." + strings.Repeat("e", 253) // 255 bytes, ".eee…" an extension of 254
	a := write(t, filepath.Join(d1, long), "1")
	b := write(t, filepath.Join(d2, long), "2")
	c := write(t, filepath.Join(d3, "Shot.PNG"), "3")
	e := write(t, filepath.Join(d1, "shot.png"), "4")
	files, err := Load([]string{a, b, c, e})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		k := strings.ToLower(f.Name)
		if seen[k] || len(f.Name) > proto.MaxDropName || f.Name == "" {
			t.Fatalf("names %q", names(files))
		}
		seen[k] = true
	}
	if files[3].Name != "shot-2.png" {
		t.Fatalf("names %q", names(files))
	}
}

func names(files []File) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Name)
	}
	return out
}

func TestAPipeIsNotReadAsAFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip("no mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() { _, err := readAtMost(p, 10); done <- err }()
	select {
	case err := <-done:
		var nf NotFileError
		if !errors.As(err, &nf) {
			t.Fatalf("readAtMost of a pipe: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe blocks")
	}
}

func TestPasteable(t *testing.T) {
	if err := Pasteable([]string{"/a b/ü.png", "/x/y"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/a/\x1b[201~", "/a/\xff", "/a/b\nc", "/a/\u009b"} {
		var ue UnpasteableError
		if err := Pasteable([]string{"/ok", p}); !errors.As(err, &ue) {
			t.Errorf("Pasteable(%q) = %v", p, err)
		}
	}
}
