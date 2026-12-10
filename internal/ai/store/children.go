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
	if err := checkID(parent); err != nil {
		return nil, err
	}
	runs, _, err := d.runs(ctx)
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
		if start, err := platform.StartTime(r.Pid); err != nil || start != r.HostStart {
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
		rec, err := d.ReadRecord(id)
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
