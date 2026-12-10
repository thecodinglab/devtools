package harness

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// lines is a reader of generated lines, so that a test of 64 MiB lines does
// not hold them in memory: each part is n copies of a byte, then a newline
// when nl is set.
type lines struct{ parts []part }

type part struct {
	c  byte
	n  int
	nl bool
}

func (l *lines) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) && len(l.parts) > 0 {
		pt := &l.parts[0]
		switch {
		case pt.n > 0:
			k := min(len(p)-n, pt.n)
			for i := range k {
				p[n+i] = pt.c
			}
			n += k
			pt.n -= k
		case pt.nl:
			p[n] = '\n'
			n++
			pt.nl = false
		default:
			l.parts = l.parts[1:]
		}
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func TestALineOfExactly64MiBIsReadAndOneByteMoreIsRefused(t *testing.T) {
	src := &lines{parts: []part{{'a', MaxLine, true}, {'b', MaxLine + 1, true}, {'c', 2, true}}}
	r := NewLineReader(src, 0)

	line, err := r.Next()
	if err != nil {
		t.Fatalf("a line of exactly MaxLine bytes: %v", err)
	}
	if len(line) != MaxLine || line[0] != 'a' || line[len(line)-1] != 'a' {
		t.Fatalf("the line of MaxLine bytes came back as %d bytes", len(line))
	}
	if c := cap(r.buf); c > MaxLine+1 {
		t.Fatalf("the buffer grew to %d bytes, past the bound of %d", c, MaxLine+1)
	}

	line, err = r.Next()
	var long *LineTooLongError
	if !errors.As(err, &long) || !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("a line of MaxLine+1 bytes: got %d bytes and %v, want a LineTooLongError", len(line), err)
	}
	if long.Len != MaxLine+1 || long.Max != MaxLine {
		t.Fatalf("the error reports %d of at most %d bytes, want %d of %d", long.Len, long.Max, MaxLine+1, MaxLine)
	}
	if c := cap(r.buf); c > MaxLine+1 {
		t.Fatalf("the buffer grew to %d bytes while skipping, past the bound of %d", c, MaxLine+1)
	}

	line, err = r.Next()
	if err != nil || string(line) != "cc" {
		t.Fatalf("the line after the long one: %q, %v", line, err)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("after the last line: %v, want io.EOF", err)
	}
	if cap(r.buf) > keepBuffer {
		t.Fatalf("the reader keeps a buffer of %d bytes after a long line", cap(r.buf))
	}
}

func TestAnEndlessLineCostsNoMoreThanTheBound(t *testing.T) {
	// A source that sends ten times the bound and never a newline: the
	// reader skips it all without growing its buffer past max+1 bytes.
	const max = 1000
	src := &lines{parts: []part{{'x', 10 * max, false}}}
	r := NewLineReader(src, max)
	if _, err := r.Next(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("an endless line: %v, want ErrLineTooLong", err)
	}
	if c := cap(r.buf); c > max+1 {
		t.Fatalf("the buffer grew to %d bytes, past %d", c, max+1)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("after the endless line: %v, want io.EOF", err)
	}
}

func TestLinesAreSplitWhereverTheReadsEnd(t *testing.T) {
	in := "{\"a\":1}\n\n{\"b\":2}\r\nlast"
	r := NewLineReader(iotest.OneByteReader(strings.NewReader(in)), 16)
	var got []string
	for {
		line, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(line))
	}
	want := []string{`{"a":1}`, ``, `{"b":2}`, `last`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines %q, want %q", got, want)
	}
}

func TestAReadErrorComesAfterTheLinesBeforeIt(t *testing.T) {
	boom := errors.New("boom")
	r := NewLineReader(io.MultiReader(strings.NewReader("one\ntwo"), iotest.ErrReader(boom)), 16)
	for _, want := range []string{"one", "two"} {
		line, err := r.Next()
		if err != nil || string(line) != want {
			t.Fatalf("got %q, %v; want %q", line, err, want)
		}
	}
	if _, err := r.Next(); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the reader's error", err)
	}
}
