package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"devtools/internal/ai/harness"
)

// A fork cut before a message (harness.Options.Cut) resumes the session
// it forks at the last message before that one: claude's
// --resume-session-at <uuid>, after --resume and --fork-session, loads the
// session's history up to and including the record of that uuid, and the
// fork holds nothing after it. Claude takes the uuid of a message, a user
// or an assistant record of the session's file; the caller names the user
// message the fork leaves out, so cutAt finds the record before it.
//
// Claude keeps a session's history in <config>/projects/<project>/<session
// id>.jsonl, beside the directory of its agents' transcripts
// (transcripts.go), one record a line, each with its uuid and the uuid of
// the record before it, parentUuid, null for the first. Claude 2.1.348
// chains the records of a turn so (a live session, uuids shortened):
//
//	user 2e20 (parentUuid null)  ← attachment ×11  ← assistant 152d (thinking)
//	  ← assistant 8c87 ("OK")  ← attachment 2b58 (prompt_snapshot)  ← user 851b
//
// The uuid of a user record is the uuid the driver set on the message
// (Session.Send), which is the id of its user item. A cut before 851b
// resumes at 8c87, the nearest user or assistant record up the chain: the
// attachment, system and other records between are context claude
// rebuilds, never a message it resumes at. A cut before 2e20 has no such
// record; there is nothing to fork, and the start fails with ErrNoCut, as
// it does when the file is missing, cannot be read, or holds no user
// record of that uuid.
//
// The file is found and opened as the transcripts are, with the same
// rules: the projects directory as configDir names it, then the project
// of the session's cwd, else the project directory that holds a file of
// the session's name, the file a regular file and nothing on the way a
// symlink (openInProject, openIn). The ids are those claude makes
// (agentIDPattern) or none.
//
// The file may be large and the message early, so it is read from its
// start, a line at a time, until the record of the message; the records
// before it are kept by uuid, each with its parent and whether it is a
// message, and nothing else of them. A record is never decoded: its type,
// uuid and parentUuid are peeked at the top level (peekRecord), so a
// record of many megabytes costs a walk over its bytes and no
// allocation. Claude appends a record after the one it names as its
// parent, so the chain of the message lies before it in the file.

// The bounds of a cut.
const (
	// maxCutRead is the most read of a session's file, from its start:
	// a message past it is not found. The largest session files seen
	// hold under 40 MB, and claude only appends to a file, a compaction
	// too; the bound leaves room for ten times that and more, and keeps a
	// scan to a second or two of reading.
	maxCutRead = 512 << 20
	// maxCutRecords bounds the records kept before the message, two
	// uuids and a flag each, about 40 MiB of memory at most: the session
	// files seen hold a record in every few KB or more, so a file of
	// maxCutRead bytes holds fewer.
	maxCutRecords = 1 << 18
	// maxCutWalk bounds the records walked up from the message to the
	// one before it: a turn's records between two messages are its
	// attachments and the like, a dozen in the session above.
	maxCutWalk = 4096
)

// noCut returns an error that wraps harness.ErrNoCut.
func noCut(format string, args ...any) error {
	return fmt.Errorf("claude: "+format+": %w", append(args, harness.ErrNoCut)...)
}

// cutRecord is what cutAt keeps of a record before the message: its
// parent, and whether it is a user or an assistant record.
type cutRecord struct {
	parent  string
	message bool
}

// cutAt returns the uuid that --resume-session-at takes for a fork of the
// session id cut before the user message item: the nearest user or
// assistant record up the chain from the message, in the session's file
// in claude's configuration directory configDir, whose cwd is cwd. Its
// errors wrap harness.ErrNoCut, but for ctx's own when ctx ends first.
func cutAt(ctx context.Context, configDir, cwd, id, item string) (string, error) {
	if configDir == "" {
		return "", noCut("no configuration directory of claude's")
	}
	if !agentIDPattern.MatchString(id) {
		return "", noCut("no session %s", shownID(id))
	}
	if !agentIDPattern.MatchString(item) {
		return "", noCut("no message %s", shownID(item))
	}
	projects, err := openDir(filepath.Join(configDir, "projects"))
	if err != nil {
		return "", noCut("%v", err)
	}
	defer projects.Close()
	f, err := openInProject(projects, cwd, id+".jsonl", false)
	if err != nil {
		return "", noCut("the file of the session %s: %v", shownID(id), err)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", noCut("the file of the session %s is no regular file", shownID(id))
	}

	recs := map[string]cutRecord{}
	lr := harness.NewLineReader(io.LimitReader(f, maxCutRead), maxRecordLine)
	for i := 0; ; i++ {
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		line, err := lr.Next()
		var long *harness.LineTooLongError
		switch {
		case errors.As(err, &long):
			continue
		case errors.Is(err, io.EOF):
			return "", noCut("the session %s holds no message %s in its first %d bytes", shownID(id), shownID(item), maxCutRead)
		case err != nil:
			return "", noCut("reading the session %s: %v", shownID(id), err)
		}
		r, ok := peekRecord(line)
		if !ok || r.uuid == "" {
			continue
		}
		if r.uuid == item {
			if r.typ != "user" {
				return "", noCut("%s of the session %s is a %s record, not a user message", shownID(item), shownID(id), shownID(r.typ))
			}
			return walkToMessage(recs, r.parent, id, item)
		}
		if _, dup := recs[r.uuid]; dup {
			continue
		}
		if len(recs) >= maxCutRecords {
			return "", noCut("the session %s holds more than %d records before the message %s", shownID(id), maxCutRecords, shownID(item))
		}
		recs[r.uuid] = cutRecord{parent: r.parent, message: r.typ == "user" || r.typ == "assistant"}
	}
}

// walkToMessage walks the chain up from parent, the parent of the message
// item of the session id, and returns the first user or assistant record
// on it. A chain that ends first (the message was the session's first),
// names a record the file did not hold before the message, or is longer
// than maxCutWalk, has none.
func walkToMessage(recs map[string]cutRecord, parent, id, item string) (string, error) {
	for range maxCutWalk {
		if parent == "" {
			return "", noCut("no message comes before %s in the session %s", shownID(item), shownID(id))
		}
		r, ok := recs[parent]
		if !ok {
			return "", noCut("the record %s before the message %s is not in the session %s", shownID(parent), shownID(item), shownID(id))
		}
		if r.message {
			return parent, nil
		}
		parent = r.parent
	}
	return "", noCut("no message within %d records before %s in the session %s", maxCutWalk, shownID(item), shownID(id))
}

// peeked is what peekRecord reads of a record.
type peeked struct {
	typ, uuid, parent string
}

// peekRecord returns the type, uuid and parentUuid of a line that is a
// JSON object, walking its top-level keys as peekType does and stopping
// once it has all three. A key whose value is not a plain string (null,
// a number, a string with an escape, which no uuid and no type claude
// writes has) reads as "". ok is false for a line that is not a JSON
// object as far as the walk went. It allocates the three strings only.
func peekRecord(b []byte) (r peeked, ok bool) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return r, false
	}
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return r, true
	}
	seen := 0
	for {
		key, j, ok := scanString(b, i)
		if !ok {
			return r, false
		}
		i = skipSpace(b, j)
		if i >= len(b) || b[i] != ':' {
			return r, false
		}
		i = skipSpace(b, i+1)
		var dst *string
		switch string(key) {
		case "type":
			dst = &r.typ
		case "uuid":
			dst = &r.uuid
		case "parentUuid":
			dst = &r.parent
		}
		if dst != nil && i < len(b) && b[i] == '"' {
			val, _, ok := scanString(b, i)
			if !ok {
				return r, false
			}
			if bytes.IndexByte(val, '\\') < 0 {
				*dst = string(val)
			}
		}
		if dst != nil {
			if seen++; seen == 3 {
				return r, true
			}
		}
		j, ok = skipValue(b, i)
		if !ok {
			return r, false
		}
		i = skipSpace(b, j)
		if i >= len(b) {
			return r, false
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case '}':
			return r, true
		default:
			return r, false
		}
	}
}
