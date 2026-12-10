package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// The bounds of the item log.
const (
	// MaxItemLine bounds one line of the log. An item whose JSON is
	// longer is cut with conv.Fit and marked Cut: the log is for drawing
	// the history and for the carried context, which shortens results
	// anyway.
	MaxItemLine = 1 << 20
	// MaxItemLog bounds the whole log. Once it is reached the host stops
	// appending: the log is append-only, and a conversation that long is
	// summarized when it switches harness (section 5) anyway.
	MaxItemLog = 256 << 20
	// ReadBack is how much of the end of the log ReadItems reads by
	// default: enough for the history a resumed view draws.
	ReadBack = 8 << 20
)

// Entry is one line of the item log: a final snapshot of an item (one
// that no longer runs), the segment of the conversation it belongs to and
// when the host logged it. An item logged twice (a harness that updated a
// finished item) is read back as its last entry.
type Entry struct {
	Segment int          `json:"segment"`
	At      time.Time    `json:"at"`
	Cut     bool         `json:"cut,omitempty"`
	Item    harness.Item `json:"item"`
}

// ErrLogFull is returned by Append once the log has reached MaxItemLog.
var ErrLogFull = errors.New("store: the item log is full")

// ItemLog is the open item log of a conversation, held by its host. It is
// not safe for concurrent use: the goroutine that owns the host's state
// appends to it.
type ItemLog struct {
	f    *os.File
	size int64
	max  int64
}

// OpenItemLog opens the item log of the conversation id for appending,
// creating it with mode 0600. The caller holds the conversation's lock, so
// no other host appends meanwhile.
//
// A log whose last byte is not a newline ends in a line a host was
// writing when it died. That fragment is ended here with a newline before
// anything is appended: ReadItems then skips it as a line that does not
// parse, instead of the first new entry being glued onto it and lost with
// it.
func (d Dir) OpenItemLog(id string) (*ItemLog, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	path := d.ItemsPath(id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("store: %w", err)
	}
	size := fi.Size()
	if size > 0 {
		torn, err := endsTorn(path, size)
		if err == nil && torn {
			var n int
			n, err = f.Write([]byte{'\n'})
			size += int64(n)
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("store: the end of the item log: %w", err)
		}
	}
	return &ItemLog{f: f, size: size, max: MaxItemLog}, nil
}

// endsTorn reports whether the byte at size-1 of the file at path, its
// last, is not a newline. It reads that one byte.
func endsTorn(path string, size int64) (bool, error) {
	r, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer r.Close()
	var last [1]byte
	if _, err := r.ReadAt(last[:], size-1); err != nil {
		return false, err
	}
	return last[0] != '\n', nil
}

// Append writes one entry as one line, in one write. It returns
// ErrLogFull, and writes nothing, when the line would take the log past
// its bound.
func (l *ItemLog) Append(e Entry) error {
	if it, cut := conv.Fit(e.Item, MaxItemLine-256); cut {
		e.Item, e.Cut = it, true
	}
	b, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("store: an item: %w", err)
	}
	b = append(b, '\n')
	if len(b) > MaxItemLine || l.size+int64(len(b)) > l.max {
		return ErrLogFull
	}
	n, err := l.f.Write(b)
	l.size += int64(n)
	if err != nil {
		return fmt.Errorf("store: the item log: %w", err)
	}
	return nil
}

// Close closes the log.
func (l *ItemLog) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// ReadItems reads back the entries of the item log of the conversation
// id from its last max bytes (ReadBack when max is not positive), in the
// order they were logged, each item once, at its last entry's position. A
// line cut by the start of the window, and lines that do not parse, are
// skipped. A log that does not exist has no entries; one that is not a
// regular file is ErrNotRegular, and is not read (openRead).
func (d Dir) ReadItems(id string, max int64) ([]Entry, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if max <= 0 {
		max = ReadBack
	}
	f, fi, err := openRead(d.ItemsPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer f.Close()
	start := max64(0, fi.Size()-max)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if start > 0 {
		// The window begins inside a line unless the byte before it ends
		// one; either way the first line is not known to be whole.
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil, nil
		}
		b = b[i+1:]
	}
	var all []Entry
	last := map[string]int{}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			// The last line has no end: a host died while it was written.
			break
		}
		line := b[:i]
		b = b[i+1:]
		var e Entry
		if json.Unmarshal(line, &e) != nil || e.Item.ID == "" {
			continue
		}
		last[e.Item.ID] = len(all)
		all = append(all, e)
	}
	out := all[:0]
	for i, e := range all {
		if last[e.Item.ID] == i {
			out = append(out, e)
		}
	}
	return out, nil
}

// ScanItems reads the whole item log of the conversation id from its
// start and calls fn with every entry, in the order they were logged, an
// item logged twice once per entry. It reads in bounded pieces and holds
// one line at a time: a line longer than MaxItemLine, which Append never
// writes, is skipped unread, as are lines that do not parse and a last
// line without its end; it reads no more than MaxItemLog and one line
// beyond, the most a log can hold. A log that does not exist has no
// entries; one that is not a regular file is ErrNotRegular, and is not
// read (openRead).
func (d Dir) ScanItems(id string, fn func(Entry)) error {
	if err := checkID(id); err != nil {
		return err
	}
	f, _, err := openRead(d.ItemsPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.LimitReader(f, MaxItemLog+MaxItemLine), 64<<10)
	var line []byte
	long := false // the line read so far is longer than MaxItemLine
	for {
		part, err := r.ReadSlice('\n')
		if !long {
			if len(line)+len(part) > MaxItemLine {
				long, line = true, line[:0]
			} else {
				line = append(line, part...)
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil:
			// The end of the log, or of what is read of it: a line
			// without its end is one a host was writing when it died.
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("store: %w", err)
		}
		if !long {
			var e Entry
			if json.Unmarshal(line, &e) == nil && e.Item.ID != "" {
				fn(e)
			}
		}
		line, long = line[:0], false
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
