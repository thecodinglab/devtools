package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// StartFailure is <state>/ai/prepared/<id>.failed: why the last start of a
// conversation that is resumed, or was prepared, failed, for whoever asked
// for it and does not see its terminal (ai.start of devtools phone). The
// host writes it when the harness did not start or did not take the first
// message, and removes it once a start succeeded; a reader looks at At for
// whether it is the start it waits for.
type StartFailure struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"` // the harness's own words, untrusted
}

// MaxStartFailure bounds the text of a StartFailure, in bytes.
const MaxStartFailure = 2 << 10

// StartFailurePath returns the path of the StartFailure of the
// conversation id.
func (d Dir) StartFailurePath(id string) string { return filepath.Join(d.Prepared(), id+failedSuffix) }

const failedSuffix = ".failed"

// WriteStartFailure writes f, its text cut to MaxStartFailure, atomically
// with mode 0600.
func (d Dir) WriteStartFailure(id string, f StartFailure) error {
	if err := checkID(id); err != nil {
		return err
	}
	if len(f.Text) > MaxStartFailure {
		f.Text = f.Text[:MaxStartFailure]
	}
	f.Text = strings.ToValidUTF8(f.Text, "")
	b, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("store: the failed start of %s: %w", id, err)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Prepared()); err != nil {
		return err
	}
	return writeAtomic(d.StartFailurePath(id), append(b, '\n'))
}

// ReadStartFailure reads why the last start of the conversation id failed;
// none is an error matching os.ErrNotExist.
func (d Dir) ReadStartFailure(id string) (StartFailure, error) {
	var f StartFailure
	if err := checkID(id); err != nil {
		return f, err
	}
	b, err := readBounded(d.StartFailurePath(id), 8*MaxStartFailure) // JSON may escape every byte
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return StartFailure{}, fmt.Errorf("store: the failed start of %s: %w", id, err)
	}
	return f, nil
}

// RemoveStartFailure removes the StartFailure of the conversation id; none
// is no error.
func (d Dir) RemoveStartFailure(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := os.Remove(d.StartFailurePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
