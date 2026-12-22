package store

import (
	"context"
	"slices"
	"strings"

	"devtools/internal/platform"
)

// LiveChild is a conversation that another one spawned, with the run file
// of the host that runs it now.
type LiveChild struct {
	Record *Record
	Run    Run
}

// LiveChildren returns the live children of the conversation parent: the
// conversations whose record names parent as Parent and whose host runs
// now, judged as LiveRun judges it (the run file's pid is a process that
// started at the time the host recorded for itself). It is what the
// children sidebar of the parent's view lists (section 2 of
// docs/ai-plan.md).
//
// It starts from the run files, one per live host, rather than from the
// records, which a machine keeps for every conversation it ever had: it
// looks at no more than maxRunFiles names of the run directory, reads at
// most MaxRunFile bytes of each run file and MaxRecord bytes of the record
// of each live host, and reads no record twice. A run file or a record that
// cannot be read is passed over. Of two live run files of one child, which
// only a host that lost its lock without ending could leave, the newer
// generation wins. The children come in the order they were created, then
// by id.
//
// ctx bounds the look: it is looked at before each run file, each process
// and each record, and once it is done LiveChildren returns its error and
// no children, so a caller with a deadline never takes a list read past
// it.
func (d Dir) LiveChildren(ctx context.Context, parent string) ([]LiveChild, error) {
	return d.liveChildren(ctx, parent, childReader{run: ReadRunFile, record: d.ReadRecord, running: platform.Running})
}

// childReader is what liveChildren reads with: the files themselves, or what
// a ChildWatch kept of them.
type childReader struct {
	run     func(path string) (RunFile, error)
	record  func(id string) (*Record, error)
	running func(pid int, start int64) (bool, error)
}

// liveChildren is LiveChildren with the readers of read.
func (d Dir) liveChildren(ctx context.Context, parent string, read childReader) ([]LiveChild, error) {
	if err := checkID(parent); err != nil {
		return nil, err
	}
	runs, _, err := d.runs(ctx, read.run)
	if err != nil {
		return nil, err
	}
	live := map[string]Run{}
	for _, r := range runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.HostStart == 0 || r.ID == parent {
			continue
		}
		if ok, err := read.running(r.Pid, r.HostStart); err != nil || !ok {
			continue
		}
		if best, ok := live[r.ID]; !ok || r.Gen > best.Gen {
			live[r.ID] = r
		}
	}
	var out []LiveChild
	for id, r := range live {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rec, err := read.record(id)
		if err != nil || rec.Parent != parent {
			continue
		}
		out = append(out, LiveChild{Record: rec, Run: r})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b LiveChild) int {
		if c := a.Record.Created.Compare(b.Record.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Record.ID, b.Record.ID)
	})
	return out, nil
}

// IsDescendant reports whether the conversation id descends from the
// conversation ancestor: whether walking Record.Parent upwards from id
// reaches ancestor. It is strict, so a conversation is never its own
// descendant. conversation_send and conversation_interrupt reach only the
// descendants of their caller (section 9 of docs/ai-plan.md, "Identity").
//
// The walk is bounded: it reads at most MaxSpawnDepth+1 records, each at
// most MaxRecord bytes, as no spawn makes a chain deeper than
// MaxSpawnDepth. It ends false at a record that is missing or cannot be
// read, at one without a parent, at a parent that is no valid id, at a
// record it has read already (a cycle, which only hand-written records
// make) and at the bound. Only an id or an ancestor that is no valid id is
// an error.
//
// Each record is written by its conversation's own host, and any process
// of the user can write one that names any parent: a forged record makes a
// conversation a descendant of another. That is accepted, since both
// harnesses run with every permission of the user anyway (section 9,
// "Every permission, explicitly"); the walk guards against mistakes and
// runaway models, not against the user's own processes.
func (d Dir) IsDescendant(ancestor, id string) (bool, error) {
	if err := checkID(ancestor); err != nil {
		return false, err
	}
	if err := checkID(id); err != nil {
		return false, err
	}
	if ancestor == id {
		return false, nil
	}
	seen := map[string]bool{id: true}
	cur := id
	for range MaxSpawnDepth + 1 {
		rec, err := d.ReadRecord(cur)
		switch {
		case err != nil || rec.Parent == "":
			return false, nil
		case rec.Parent == ancestor:
			return true, nil
		case seen[rec.Parent] || !Valid(rec.Parent):
			return false, nil
		}
		seen[rec.Parent] = true
		cur = rec.Parent
	}
	return false, nil
}
