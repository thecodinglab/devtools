package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/ai/wire"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// maxWhole bounds one item asked for alone: a frame less its envelope and
// the conversation beside it.
const maxWhole = proto.MaxMessage - 256<<10

func errNoConversation() error {
	return &CallError{phonewire.CodeNoConversation, "this machine has no such conversation"}
}

func errNoItem(text string) error { return &CallError{phonewire.CodeNoItem, text} }

// record is the record of the conversation id.
func (o *Options) record(id string) (store.Dir, *store.Record, error) {
	d, err := o.state()
	if err != nil {
		return d, nil, err
	}
	if !store.Valid(id) {
		return d, nil, invalid("not the id of a conversation")
	}
	r, err := d.ReadRecord(id)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil, errNoConversation()
	}
	return d, r, err
}

// items answers with a part of the log of a conversation. The log is read
// twice, one line at a time: first for the order of the ids, then for the
// items that are asked for, so that a log of 256 MiB is never held.
func (o *Options) items(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.Items
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	if q.Limit < 0 || q.Bytes < 0 || q.Item != "" && q.Before != "" {
		return nil, nil, invalid("limit and bytes are not negative, and item and before exclude each other")
	}
	d, rec, err := o.record(q.Conversation)
	if err != nil {
		return nil, nil, err
	}
	limit := min(orDefault(q.Limit, phonewire.ItemsDefault), phonewire.ItemsMax)
	bytes := min(orDefault(q.Bytes, phonewire.ItemsDefaultBytes), phonewire.ItemsMaxBytes)

	place := map[string]int{} // of the ids, in the order they were first written
	var order []string
	if err := d.ScanItems(q.Conversation, func(e store.Entry) {
		if _, ok := place[e.Item.ID]; !ok {
			place[e.Item.ID] = len(order)
			order = append(order, e.Item.ID)
		}
	}); err != nil {
		return nil, nil, err
	}
	first, end, fit := 0, len(order), wire.StateItemMax
	switch {
	case q.Item != "":
		at, ok := place[q.Item]
		if !ok {
			return nil, nil, errNoItem("the log does not hold this item")
		}
		first, end, fit, bytes = at, at+1, maxWhole, maxWhole
	case q.Before != "":
		at, ok := place[q.Before]
		if !ok {
			return nil, nil, errNoItem("the log does not hold the item before which to read")
		}
		end = at
		fallthrough
	default:
		first = max(0, end-limit)
	}
	got := make([]store.Entry, end-first)
	if err := d.ScanItems(q.Conversation, func(e store.Entry) {
		if at, ok := place[e.Item.ID]; ok && first <= at && at < end {
			seg := e.Segment
			if old := got[at-first]; old.Item.ID != "" {
				seg = old.Segment // where the item was first written
			}
			got[at-first], got[at-first].Segment = e, seg
		}
	}); err != nil {
		return nil, nil, err
	}

	r := phonewire.ItemsReply{Items: []harness.Item{}, Conversation: conversationInfo(d, rec)}
	// From the newest back, until bytes are full.
	used, from := 0, len(got)
	for i := len(got) - 1; i >= 0; i-- {
		it, cut := conv.Fit(got[i].Item, min(fit, bytes))
		b, err := json.Marshal(it)
		if err != nil {
			return nil, nil, err
		}
		if used += len(b) + 1; used > bytes && i < len(got)-1 {
			break
		}
		got[i].Item, got[i].Cut, from = it, got[i].Cut || cut, i
	}
	got = got[from:]
	r.First = first + from
	for i, e := range got {
		r.Items = append(r.Items, e.Item)
		if e.Cut {
			r.Cut = append(r.Cut, e.Item.ID)
		}
		if i > 0 && got[i-1].Segment == e.Segment || e.Segment < 0 || e.Segment >= len(rec.Segments) {
			continue
		}
		sg := rec.Segments[e.Segment]
		cs := conv.Segment{Harness: sg.Harness, Model: sg.Model, AtItem: i, Restarted: sg.Restarted, Carried: sg.Carried}
		if sg.Took != "" { // as the host has it (host.go)
			cs.Model, cs.Reported = sg.Took, true
		}
		r.Segments = append(r.Segments, cs)
	}
	return r, nil, nil
}

func orDefault(n, d int) int {
	if n == 0 {
		return d
	}
	return n
}

// conversationInfo is the conversation of the record. The status of one whose host has
// gone is ended, whatever a host that was killed left in the record.
func conversationInfo(d store.Dir, r *store.Record) phonewire.ConversationInfo {
	c := phonewire.ConversationInfo{
		ID: r.ID, Title: r.Title, Cwd: r.Cwd, Project: r.Project, Worktree: r.Worktree,
		Status: conv.Status(r.StatusLast), Updated: r.Updated.UnixMilli(), Parent: r.Parent,
	}
	if s, ok := r.Last(); ok {
		c.Harness, c.Model = s.Harness, s.Model
	}
	if _, c.Live = d.LiveRun(r.ID); !c.Live || c.Status == "" {
		c.Status = conv.Ended
	}
	if t := r.LastTurn; t != nil {
		c.LastTurn = &phonewire.LastTurn{Ref: t.Ref, Ended: t.Ended, Status: t.Status, Err: t.Err, Final: t.Final, Truncated: t.FinalTruncated}
	}
	return c
}

// item is the item id of the conversation as it is known now: from the
// running host, which has those that have not finished too, else from the
// log.
func (o *Options) item(ctx context.Context, d store.Dir, conversation, id string) (harness.Item, error) {
	var found harness.Item
	if err := d.ScanItems(conversation, func(e store.Entry) {
		if e.Item.ID == id {
			found = e.Item
		}
	}); err != nil {
		return found, err
	}
	if found.ID != "" {
		return found, nil
	}
	if socket, ok := d.Live(conversation); ok {
		c, err := wire.Dial(ctx, socket)
		if err == nil {
			defer c.Close()
			if w, err := c.Hello(ctx); err == nil && w.Conversation == conversation {
				if it, err := c.Item(ctx, id); err == nil {
					return it, nil
				}
			}
		}
	}
	return found, errNoItem("the conversation has no such item")
}

// --- images ---

// imagePut takes an image and keeps it where the clipboard's images lie.
func (o *Options) imagePut(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.ImagePut
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	if q.Size < 1 || q.Size > phonewire.MaxImage {
		return nil, nil, invalid(fmt.Sprintf("an image has 1 to %d bytes", phonewire.MaxImage))
	}
	if q.Name == "" || len(q.Name) > 255 || cut(q.Name, 255) != q.Name || q.Name != oneLine(q.Name, 255) || q.Name[0] == '.' || slices.Contains([]byte(q.Name), '/') {
		return nil, nil, invalid("the name is not that of a plain file")
	}
	b := make([]byte, q.Size)
	if _, err := io.ReadFull(c.In, b); err != nil {
		return nil, nil, invalid("the image was cut short")
	}
	if imageType(b) == "" {
		return nil, nil, invalid("the file is no PNG, JPEG, GIF or WebP")
	}
	d, err := o.state()
	if err != nil {
		return nil, nil, err
	}
	if err := d.Make(); err != nil {
		return nil, nil, err
	}
	path, err := d.SaveImage(q.Name, b)
	if err != nil {
		return nil, nil, err
	}
	return phonewire.ImagePutReply{Path: path}, nil, nil
}

// imageGet sends an image of an item. The path is the item's, so the app
// can read no file it was not shown; and a file that holds no image by its
// first bytes is not sent.
func (o *Options) imageGet(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.ImageGet
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	d, _, err := o.record(q.Conversation)
	if err != nil {
		return nil, nil, err
	}
	it, err := o.item(ctx, d, q.Conversation, q.Item)
	if err != nil {
		return nil, nil, err
	}
	if q.Index < 0 || q.Index >= len(it.ImagePaths) {
		return nil, nil, errNoItem("the item has no such image")
	}
	path := it.ImagePaths[q.Index]
	b, ok, err := readBounded(path, phonewire.MaxImage)
	if err != nil || !ok {
		return nil, nil, errNoItem("the file of the image is gone")
	}
	kind := imageType(b)
	if kind == "" {
		return nil, nil, errNoItem("the file is no image any more")
	}
	return phonewire.ImageGetReply{Name: oneLine(baseName(path), 255), MediaType: kind, Size: int64(len(b))},
		func(w io.Writer) error { _, err := w.Write(b); return err }, nil
}

func baseName(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[i+1:]
		}
	}
	return path
}

// imageType is the media type of the image b holds by its first bytes, ""
// for anything but the four a harness takes.
func imageType(b []byte) string {
	has := func(at int, s string) bool { return len(b) >= at+len(s) && string(b[at:at+len(s)]) == s }
	switch {
	case has(0, "\x89PNG\r\n\x1a\n"):
		return "image/png"
	case has(0, "\xff\xd8\xff"):
		return "image/jpeg"
	case has(0, "GIF87a"), has(0, "GIF89a"):
		return "image/gif"
	case has(0, "RIFF") && has(8, "WEBP"):
		return "image/webp"
	}
	return ""
}
