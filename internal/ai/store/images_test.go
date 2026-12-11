package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAnImageFromTheClipboardIsAPrivateFileOfItsOwnUntilItIsOld(t *testing.T) {
	d := At(filepath.Join(t.TempDir(), "ai"))
	a, err := d.SaveImage("clipboard.png", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.SaveImage("clipboard.png", []byte("two"))
	if err != nil {
		t.Fatal(err)
	}
	if a == b || filepath.Base(a) != "clipboard.png" || !strings.HasPrefix(a, d.Images()+string(filepath.Separator)) {
		t.Fatalf("the images are at %s and %s", a, b)
	}
	for path, want := range map[string]string{a: "one", b: "two"} {
		got, err := os.ReadFile(path)
		fi, serr := os.Stat(path)
		di, derr := os.Stat(filepath.Dir(path))
		if err != nil || serr != nil || derr != nil || string(got) != want || fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Fatalf("%s holds %q (%v), mode %v in a directory of mode %v", path, got, err, fi.Mode(), di.Mode())
		}
	}

	// An image older than ImageLife goes when the next one is written; what
	// is not an image's directory stays.
	old := time.Now().Add(-ImageLife - time.Hour)
	if err := os.Chtimes(filepath.Dir(a), old, old); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(d.Images(), "not-an-image")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(other, old, old)
	if _, err := d.SaveImage("clipboard.jpg", []byte("three")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Errorf("the old image is still there: %v", err)
	}
	for _, p := range []string{b, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s went: %v", p, err)
		}
	}

	for _, bad := range []string{"", ".", "..", "a/b.png", strings.Repeat("a", 256)} {
		if _, err := d.SaveImage(bad, []byte("x")); err == nil {
			t.Errorf("the name %q was taken", bad)
		}
	}
}
