package host

import (
	"context"
	"errors"
	"fmt"
	"os"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
)

// A prepared conversation (section 7 of docs/mobile-protocol.md): one the
// user started from a phone, which lies in the store as a file of its own
// (store.Prepared) until a host starts it. A resume of an id that has no
// record looks for one, before it looks for a spawn spec, and starts it as
// `devtools ai` in its directory would: the user's own, with their MCP
// servers, under no quota and with nobody waiting for it.
//
// Its first message goes through the pending write of any message under a
// client id (client.go), with the conversation's own id as the client, and
// the file goes only once the message has a ref in the record
// (settleClient). So a host that ends in between leaves both the record and
// the file, and the next one sends the message when the record does not
// know it, and does not when it does: with its ref it was sent, and
// without one it may have been, which nobody repeats: the log says so, and
// ai.start tells the phone (store.Dir.First).

// takePrepared reads the prepared conversation of h.id into h.prepared, nil
// for none. The conversation's lock is held.
func (h *Host) takePrepared() error {
	p, err := h.dir.ReadPrepared(h.id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("host: %w", err)
	}
	h.prepared = p
	if h.o.Effort == "" {
		h.o.Effort = p.Effort
	}
	return nil
}

// startPrepared makes h.rec the record of the new conversation h.prepared
// describes and returns its first segment. From then on the start is that
// of a new conversation, not a resume; should it fail, the record goes and
// the file stays, for the next start.
func (h *Host) startPrepared() store.Segment {
	p := h.prepared
	machine := h.o.Machine
	if machine == "" {
		machine, _ = os.Hostname()
	}
	now := h.now()
	seg := store.Segment{Harness: p.Harness, Model: p.Model}
	h.rec = store.Record{
		ID: h.id, Machine: machine, Cwd: p.Cwd, Title: titleOf(p.Title), Origin: store.OriginTUI,
		Created: now, Updated: now, StatusLast: string(conv.Idle),
		Segments: []store.Segment{seg}, First: p.First,
	}
	h.o.Resume, h.created = false, true
	h.logf("%s was started from the phone %q", h.id, p.Device)
	return seg
}

// sendPrepared sends the first message of h.prepared, unless the record
// says it was sent, and removes the file of one that has no message. It
// runs in Start, after the owner goroutine has started and before the
// endpoint serves, within ctx, the bound of the start. An error means that
// the message was not sent; one that may have been is logged and no error.
func (h *Host) sendPrepared(ctx context.Context) error {
	p := h.prepared
	if p.Prompt == "" && len(p.Images) == 0 {
		h.do(ctx, h.preparedDone)
		return nil
	}
	in := harness.Input{Text: p.Prompt}
	for _, path := range p.Images {
		in.Images = append(in.Images, harness.Image{Path: path})
	}
	_, err := local{h}.SendClient(ctx, in, h.id)
	switch {
	case errors.Is(err, conv.ErrUncertain):
		h.logf("the first message of %s, from the phone, may have been sent already: %v", h.id, err)
		return nil
	case err != nil:
		return fmt.Errorf("host: sending the first message to %s: %w", h.id, err)
	}
	h.do(ctx, h.preparedDone) // the ref was in the record already
	return nil
}

// preparedDone removes the file of the prepared conversation, whose first
// message has a ref in the record. Owner goroutine.
func (h *Host) preparedDone() {
	if h.prepared == nil {
		return
	}
	h.prepared = nil
	if err := h.dir.RemovePrepared(h.id); err != nil {
		h.logf("the prepared conversation %s: %v", h.id, err)
	}
}

// noteFailure keeps why the start of a conversation failed where whoever
// asked for it can read it (store.StartFailure): a phone sees neither the
// pane nor its terminal.
func (h *Host) noteFailure(err error) {
	if werr := h.dir.WriteStartFailure(h.id, store.StartFailure{At: h.now(), Text: err.Error()}); werr != nil {
		h.logf("the failed start of %s: %v", h.id, werr)
	}
}
