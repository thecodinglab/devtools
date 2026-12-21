package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Draft is <state>/ai/drafts/<id>.json: what a view's composer holds for
// the conversation id and has not sent, so that closing the view, or the
// terminal going away, does not lose it. The view writes it a moment after
// the text last changed and when it closes, and removes it once the
// composer is empty: after a send, or when the draft was cleared. It reads
// it as it opens the conversation, a draft a rewind or a fork handed it
// taking precedence.
//
// Parts are the draft in order: runs of text and the images attached as
// chips between them, each image by its path (an image the view took from
// the clipboard lies under Images for ImageLife only, so a draft older
// than that may name an image that is gone, which the view then leaves
// out).
//
// The file is the view's, not the host's: the host never reads it, and
// two views of one conversation each write theirs over the other's, the
// last write winning. A conversation that has one is not Empty, so that
// the picker lists one whose only text is its draft. It goes with its
// conversation (Remove), and the
// cleanup removes the drafts of conversations that have no record any
// more (pruneDrafts).
type Draft struct {
	Parts []DraftPart `json:"parts"`
}

// DraftPart is a run of a draft's text, or an image of it.
type DraftPart struct {
	Text  string `json:"text,omitempty"`
	Image string `json:"image,omitempty"`
}

// Empty reports whether the draft holds neither text nor an image.
func (d Draft) Empty() bool {
	for _, p := range d.Parts {
		if p.Text != "" || p.Image != "" {
			return false
		}
	}
	return true
}

// MaxDraft bounds the JSON of a draft. A draft longer than that, a large
// paste never sent, is not kept: WriteDraft removes the one written
// before and returns an error, so that no older and shorter draft comes
// back in its place.
const MaxDraft = 1 << 20

// Drafts returns <root>/drafts, the directory of the composers' drafts.
// Make does not create it; WriteDraft does, 0700, when it writes the
// first.
func (d Dir) Drafts() string { return filepath.Join(d.root, "drafts") }

// DraftPath returns the path of the draft of the conversation id.
func (d Dir) DraftPath(id string) string { return filepath.Join(d.Drafts(), id+".json") }

// WriteDraft writes the draft of the conversation id atomically with mode
// 0600, or removes it when dr is empty; a draft that is gone already is no
// error. A draft whose JSON is longer than MaxDraft removes the one there
// and is an error.
func (d Dir) WriteDraft(id string, dr Draft) error {
	if err := checkID(id); err != nil {
		return err
	}
	remove := func() error {
		if err := os.Remove(d.DraftPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
		return nil
	}
	if dr.Empty() {
		return remove()
	}
	b, err := json.Marshal(dr)
	if err != nil {
		return fmt.Errorf("store: the draft of %s: %w", id, err)
	}
	if len(b) > MaxDraft {
		if err := remove(); err != nil {
			return err
		}
		return fmt.Errorf("%w: the draft of %s, %d bytes", errTooLarge, id, MaxDraft)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Drafts()); err != nil {
		return err
	}
	return writeAtomic(d.DraftPath(id), append(b, '\n'))
}

// ReadDraft reads the draft of the conversation id, at most MaxDraft bytes
// of it. A conversation without a draft is an error matching
// os.ErrNotExist.
func (d Dir) ReadDraft(id string) (Draft, error) {
	if err := checkID(id); err != nil {
		return Draft{}, err
	}
	b, err := readBounded(d.DraftPath(id), MaxDraft)
	if err != nil {
		return Draft{}, err
	}
	var dr Draft
	if err := json.Unmarshal(b, &dr); err != nil {
		return Draft{}, fmt.Errorf("store: the draft of %s: %w", id, err)
	}
	return dr, nil
}

// pruneDrafts removes the drafts, among the first maxScan names of the
// drafts directory, of conversations that have no record and that were
// last written before cut: the view of a conversation whose record went
// some other way than Remove (a start that failed and discarded it) leaves
// its draft behind. A draft written since cut is left, so that the draft
// of a conversation whose record is still being written is never taken.
func (d Dir) pruneDrafts(cut time.Time) {
	f, err := openDir(d.Drafts())
	if err != nil {
		return
	}
	names, err := f.Readdirnames(maxScan)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	for _, name := range names {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !Valid(id) {
			continue
		}
		if _, err := os.Lstat(d.RecordPath(id)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		path := d.DraftPath(id)
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(cut) {
			os.Remove(path)
		}
	}
}
