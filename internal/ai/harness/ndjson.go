package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// MaxLine is the longest NDJSON line a driver reads: 64 MiB, not counting
// its newline. A claude frame carries whole tool results and file contents;
// the largest P0 saw was a 118 KB transcript record, so the bound is a
// safety net, not a limit a real session meets.
const MaxLine = 64 << 20

// ErrLineTooLong is the error of a line longer than the reader's bound. The
// reader has then skipped that line and goes on with the next one.
var ErrLineTooLong = errors.New("harness: line too long")

// LineTooLongError reports a skipped line: Len is the length the reader saw
// before it gave up on it, at least Max+1.
type LineTooLongError struct {
	Max int
	Len int64
}

func (e *LineTooLongError) Error() string {
	return fmt.Sprintf("harness: a line of more than %d bytes was skipped (%d bytes)", e.Max, e.Len)
}

func (e *LineTooLongError) Unwrap() error { return ErrLineTooLong }

// LineReader reads newline-terminated lines of at most max bytes. Its
// buffer grows with the longest line it holds and never past max+1 bytes,
// so a harness that writes without end costs at most that much memory; a
// longer line is reported as a *LineTooLongError and skipped, and reading
// goes on after it. A buffer grown past a mebibyte is let go once the line
// that needed it has been read. It is not safe for concurrent use.
type LineReader struct {
	r     io.Reader
	max   int
	buf   []byte // buf[start:end] is read and not yet returned
	start int
	end   int
	err   error // the error of r, returned once buf is used up
}

// lineChunk is the first size of the buffer and the least it reads at once.
const lineChunk = 64 << 10

// keepBuffer is the largest buffer kept from one line to the next.
const keepBuffer = 1 << 20

// NewLineReader returns a LineReader over r for lines of at most max bytes;
// max <= 0 means MaxLine.
func NewLineReader(r io.Reader, max int) *LineReader {
	if max <= 0 {
		max = MaxLine
	}
	return &LineReader{r: r, max: max}
}

// Next returns the next line without its newline (and without a carriage
// return before it). The slice is valid until the next call. A last line
// without a newline is returned before io.EOF. After a *LineTooLongError
// the next call returns the line after the long one. Any other error is the
// reader's, returned once every line before it has been.
func (l *LineReader) Next() ([]byte, error) {
	if l.start == l.end && cap(l.buf) > keepBuffer {
		l.buf, l.start, l.end = nil, 0, 0
	}
	off := 0 // buf[start:start+off] holds no newline
	for {
		if i := bytes.IndexByte(l.buf[l.start+off:l.end], '\n'); i >= 0 {
			nl := l.start + off + i
			line := l.buf[l.start:nl]
			l.start = nl + 1
			return bytes.TrimSuffix(line, []byte{'\r'}), nil
		}
		off = l.end - l.start
		if off > l.max {
			return nil, l.skip()
		}
		if l.err != nil {
			if off > 0 {
				line := l.buf[l.start:l.end]
				l.start = l.end
				return line, nil
			}
			return nil, l.err
		}
		l.fill()
	}
}

// fill reads once into the buffer, moving the unreturned bytes to its start
// and growing it, by doubling, up to max+1 bytes.
func (l *LineReader) fill() {
	if l.start > 0 {
		n := copy(l.buf, l.buf[l.start:l.end])
		l.start, l.end = 0, n
	}
	if l.end == len(l.buf) {
		size := min(max(2*len(l.buf), lineChunk), l.max+1)
		if size > len(l.buf) {
			grown := make([]byte, size)
			copy(grown, l.buf[:l.end])
			l.buf = grown
		}
	}
	n, err := l.r.Read(l.buf[l.end:])
	l.end += n
	if err != nil {
		l.err = err
	}
}

// skip drops the line that has outgrown the buffer, up to and including its
// newline, reusing the buffer, and returns the error that reports it.
func (l *LineReader) skip() error {
	seen := int64(l.end - l.start)
	l.start, l.end = 0, 0
	for {
		if l.err != nil {
			return &LineTooLongError{Max: l.max, Len: seen}
		}
		n, err := l.r.Read(l.buf)
		if err != nil {
			l.err = err
		}
		if i := bytes.IndexByte(l.buf[:n], '\n'); i >= 0 {
			seen += int64(i)
			l.start, l.end = i+1, n
			return &LineTooLongError{Max: l.max, Len: seen}
		}
		seen += int64(n)
	}
}
