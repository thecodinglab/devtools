package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/ai/harness"
)

// Prepared is <state>/ai/prepared/<id>.json: a conversation the user
// started away from the machine (ai.start of devtools phone), before a
// host runs it. `devtools ai resume <id>`, for an id without a record,
// starts the new conversation it describes, as `devtools ai` in Cwd would:
// it is the user's own, with their MCP servers, spawned by nobody and
// counted against no limit. That sets it apart from a SpawnSpec.
//
// The host sends Prompt and Images as its first message, with the
// conversation's id as the Client of the message (wire.Send), and removes
// the file once that message has a ref in the record; so a host that is
// killed in between, and started again, neither loses the message nor
// sends it twice. A Prepared without a prompt or an image starts a
// conversation that waits, and is removed when the record is written.
//
// ai.start writes it under the conversation's lock, and only where there is
// none that can be sent (Prepare). PrunePrepared removes one that nothing started within PreparedLife.
type Prepared struct {
	ID      string       `json:"id"`
	Cwd     string       `json:"cwd"` // absolute and clean
	Harness harness.Name `json:"harness"`
	Model   string       `json:"model,omitempty"`
	Effort  string       `json:"effort,omitempty"`
	Prompt  string       `json:"prompt,omitempty"`
	Images  []string     `json:"images,omitempty"` // absolute paths, at most harness.MaxImages
	Title   string       `json:"title,omitempty"`
	Created time.Time    `json:"created"`
	Device  string       `json:"device,omitempty"` // the enrolment id of the phone, for the log
	First   *First       `json:"first,omitempty"`  // of Prompt and Images; WritePrepared sets it
}

// First tells the first message of a prepared conversation from another,
// also once the file and its images have gone. Both are SHA-256 sums, in
// hex. A phone that asks again names the same images, or has put them on
// the machine once more, under other paths.
type First struct {
	Asked string `json:"asked"`          // of the text and the paths of the images
	Sent  string `json:"sent,omitempty"` // of the text and the images themselves, "" when one could not be read
}

// Is reports whether f is the message of the text and the images at these
// paths. A nil f is none.
func (f *First) Is(text string, images []string) bool {
	return f != nil && (f.Asked == askedSum(text, images) || f.Sent != "" && f.Sent == sentSum(text, images))
}

func askedSum(text string, images []string) string {
	b, _ := json.Marshal(append([]string{text}, images...))
	return sum(b)
}

func sentSum(text string, images []string) string {
	if len(images) > harness.MaxImages {
		return ""
	}
	var sums []string
	for _, path := range images {
		b, err := readBounded(path, harness.MaxImageBytes)
		if err != nil {
			return ""
		}
		sums = append(sums, sum(b))
	}
	return askedSum(text, sums)
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// The bounds of a Prepared.
const (
	MaxPrepared  = 1 << 20        // bytes of its JSON
	PreparedLife = 24 * time.Hour // from Created
)

// ErrInvalidPrepared is the error of a Prepared that Check refuses.
var ErrInvalidPrepared = errors.New("store: invalid prepared conversation")

// Check reports whether a host can start p.
func (p *Prepared) Check() error {
	bad := func(what string) error { return fmt.Errorf("%w: %s", ErrInvalidPrepared, what) }
	switch {
	case !Valid(p.ID):
		return bad(fmt.Sprintf("the id %q", p.ID))
	case !p.Harness.Valid():
		return bad(fmt.Sprintf("the harness %q", p.Harness))
	case p.Cwd == "" || !filepath.IsAbs(p.Cwd) || filepath.Clean(p.Cwd) != p.Cwd:
		return bad(fmt.Sprintf("the directory %q", p.Cwd))
	case p.Created.IsZero():
		return bad("no time of creation")
	case !shortText(p.Model, maxSpawnWord) || !shortText(p.Effort, maxSpawnWord):
		return bad("the model or the effort")
	case !shortText(p.Title, maxSpawnTitle):
		return bad("the title")
	case len(p.Images) > harness.MaxImages:
		return bad(fmt.Sprintf("%d images", len(p.Images)))
	}
	for _, path := range p.Images {
		if !filepath.IsAbs(path) || len(path) > harness.MaxImagePath {
			return bad("the path of an image")
		}
	}
	return nil
}

// Prepared returns <root>/prepared. Make does not create it; WritePrepared
// does.
func (d Dir) Prepared() string { return filepath.Join(d.root, "prepared") }

// PreparedPath returns the path of the prepared conversation id.
func (d Dir) PreparedPath(id string) string { return filepath.Join(d.Prepared(), id+".json") }

// WritePrepared writes p, whose First it sets, atomically with mode 0600. One that fails Check,
// or is longer than MaxPrepared, is refused and nothing is written.
func (d Dir) WritePrepared(p *Prepared) error {
	if err := p.Check(); err != nil {
		return err
	}
	p.First = &First{Asked: askedSum(p.Prompt, p.Images), Sent: sentSum(p.Prompt, p.Images)}
	b, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("store: the prepared conversation %s: %w", p.ID, err)
	}
	if len(b)+1 > MaxPrepared {
		return fmt.Errorf("%w: the prepared conversation %s, %d bytes", errTooLarge, p.ID, MaxPrepared)
	}
	if err := d.Make(); err != nil {
		return err
	}
	if err := ownDir(d.Prepared()); err != nil {
		return err
	}
	return writeAtomic(d.PreparedPath(p.ID), append(b, '\n'))
}

// ErrSent is the error of Prepare for a conversation whose first message
// was sent, or may have been.
var ErrSent = errors.New("store: a message of the conversation was sent, or may have been")

// ErrPrepared is the error of Prepare for a conversation that is prepared
// already and can be sent.
var ErrPrepared = errors.New("store: the conversation is prepared already")

// Unsent reports whether nothing of the conversation of r was sent, and
// nothing may have been: the host that made the record could not send its
// first message.
func (d Dir) Unsent(r *Record) bool {
	return len(r.Clients) == 0 && r.ClientsDropped == 0 && d.silent(r)
}

// First is the first message of the conversation id, which was prepared,
// nil when it was not. uncertain says that nobody knows whether the harness
// got it: the host that handed it over ended before it had an answer
// (Client). It no longer is once a turn has ended or another message came,
// since the conversation went on then.
func (d Dir) First(id string) (f *First, uncertain bool, err error) {
	r, err := d.ReadRecord(id)
	switch {
	case err == nil:
		f = r.First
		uncertain = r.Turns == 0 && r.ClientsDropped == 0 && len(r.Clients) == 1 && r.Clients[0] == Client{ID: id}
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}
	if f == nil {
		p, err := d.ReadPrepared(id)
		if err == nil {
			f = p.First
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, uncertain, err
		}
	}
	return f, uncertain, nil
}

// Prepare writes p, unless something can be sent already or was. It looks
// and writes under the conversation's lock, which it waits for up to wait,
// so that of two calls at the same time one alone writes. goes reports
// whether what was prepared before can be sent: that stays, and is
// ErrPrepared. One that cannot is replaced, and with it the record a host
// left that could not send it, so that the next start is the first one. A
// host that runs the conversation is ErrBusy, a conversation that is not
// Unsent ErrSent. Each of the three leaves everything as it is: a message
// is never sent beside the one it replaces.
func (d Dir) Prepare(p *Prepared, wait time.Duration, goes func(*Prepared) bool) error {
	if err := p.Check(); err != nil {
		return err
	}
	if err := d.Make(); err != nil {
		return err
	}
	lock, err := d.LockWait(p.ID, wait)
	if err != nil {
		return err
	}
	defer lock.Release()
	if was, err := d.ReadPrepared(p.ID); err == nil && goes(was) {
		return ErrPrepared
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r, err := d.ReadRecord(p.ID)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case !d.Unsent(r):
		return ErrSent
	default:
		// The record first: cut short here, a repeat finds what it replaces.
		if err := d.Discard(p.ID); err != nil {
			return err
		}
		if err := os.Remove(d.ItemsPath(p.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
	}
	if err := d.RemoveStartFailure(p.ID); err != nil {
		return err
	}
	return d.WritePrepared(p)
}

// ReadPrepared reads and checks the prepared conversation id and leaves it
// where it is. One that does not exist, or was made PreparedLife or longer
// ago, is an error matching os.ErrNotExist.
func (d Dir) ReadPrepared(id string) (*Prepared, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	b, err := readBounded(d.PreparedPath(id), MaxPrepared)
	if err != nil {
		return nil, err
	}
	var p Prepared
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrInvalidPrepared, id, err)
	}
	if p.ID != id {
		return nil, fmt.Errorf("%w: the file of %s names %q", ErrInvalidPrepared, id, p.ID)
	}
	if err := p.Check(); err != nil {
		return nil, err
	}
	if time.Since(p.Created) >= PreparedLife {
		return nil, fmt.Errorf("store: the prepared conversation %s is too old: %w", id, os.ErrNotExist)
	}
	return &p, nil
}

// RemovePrepared removes the prepared conversation id; one that is gone
// already is no error.
func (d Dir) RemovePrepared(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if err := os.Remove(d.PreparedPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// Unprepare removes p, which Prepare wrote, unless a host runs the
// conversation or another took its place.
func (d Dir) Unprepare(p *Prepared) error {
	lock, err := d.Lock(p.ID)
	if err != nil {
		return err
	}
	defer lock.Release()
	if is, err := d.ReadPrepared(p.ID); err != nil || !is.Created.Equal(p.Created) || is.First == nil || *is.First != *p.First {
		return err
	}
	return d.RemovePrepared(p.ID)
}

// PrunePrepared removes, among the first maxScan names of the directory,
// the prepared conversations and the failed starts (StartFailure) last
// written PreparedLife or longer before now. ai.start calls it before it
// writes one.
func (d Dir) PrunePrepared(now time.Time) {
	f, err := openDir(d.Prepared())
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
		if !ok {
			id, ok = strings.CutSuffix(name, failedSuffix)
		}
		if !ok || !Valid(id) {
			continue
		}
		path := filepath.Join(d.Prepared(), name)
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) >= PreparedLife {
			os.Remove(path)
		}
	}
}
