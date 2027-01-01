package devgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Bounds of a Review.
const (
	// reviewMaxFiles is the most files a Review names; the rest is counted.
	reviewMaxFiles = 2000
	// reviewScanBytes is the most of git's patch a Review reads to find the
	// files that still fit: 64 MiB. A file git had not come to by then is
	// left out as one that does not fit.
	reviewScanBytes = 64 << 20
	// reviewRecordBytes bounds one record of git's listing, a path mostly:
	// 64 KiB, far above what a file system takes.
	reviewRecordBytes = 64 << 10
)

// reviewDiff is the git that compares two trees for a Review: the plumbing,
// which none of the user's settings for reading diffs (prefixes, context,
// order, colour) reaches, with renames found, and with an empty context line
// written as a line with a space, so that every line of a hunk begins with
// its sign.
var reviewDiff = []string{
	"-c", "diff.suppressBlankEmpty=false",
	"diff-tree", "-r", "-M", "--no-color", "--no-ext-diff", "--no-textconv", "--submodule=short",
}

// WorktreeReview is the ReviewFunc of the program.
func WorktreeReview(ctx context.Context, worktree string, base BaseKind, file string, max int) (Review, error) {
	if base == "" {
		base = BaseMain
	}
	if max <= 0 {
		max = DiffDefaultBytes
	}
	if max > DiffMaxBytes {
		max = DiffMaxBytes
	}
	ref, commit, err := ResolveBaseRef(ctx, worktree, base)
	if err != nil {
		return Review{}, err
	}
	from, err := revParseTree(ctx, worktree, commit)
	if err != nil {
		return Review{}, err
	}
	to, err := Snapshot(ctx, worktree)
	if err != nil {
		return Review{}, err
	}
	r := Review{Ref: ref, Commit: commit}
	list, err := listChanges(ctx, worktree, from, to, file)
	if err != nil {
		return Review{}, err
	}
	r.Files, r.Omitted, r.Additions, r.Deletions = list.files, list.omitted, list.additions, list.deletions
	if file == "" {
		p, err := readPatch(ctx, worktree, from, to, r.Files, 0, max, false)
		if err != nil {
			return Review{}, err
		}
		r.Patch = p
		return r, nil
	}
	if list.asked == nil {
		r.Files, r.Omitted = nil, 0
		return r, nil
	}
	// The file alone: git is asked for its path, and for the old one of a
	// rename, which is what makes the two a rename again. The paths may
	// hold more than that (a directory where a file was), so its place is
	// looked up in the list of what they hold.
	f := *list.asked
	paths := []string{f.Path}
	if f.OldPath != "" {
		paths = append(paths, f.OldPath)
	}
	part, err := listChanges(ctx, worktree, from, to, file, paths...)
	if err != nil {
		return Review{}, err
	}
	if part.asked == nil || part.askedAt >= len(part.files) {
		return Review{}, fmt.Errorf("git does not show %q by itself", file)
	}
	r.Files, r.Omitted = part.files[part.askedAt:part.askedAt+1], 0
	before := 0
	for _, o := range part.files[:part.askedAt] {
		before += o.sections()
	}
	if r.Patch, err = readPatch(ctx, worktree, from, to, r.Files, before, max, true, paths...); err != nil {
		return Review{}, err
	}
	return r, nil
}

// sections is how many parts git's patch has for the file: a change of type
// (a file that became a link, say) is written as a deletion and an addition.
func (f ReviewFile) sections() int {
	if f.typeChange {
		return 2
	}
	return 1
}

// changeList is what a listing of changes holds: the first files, the
// totals of all, and the file that was asked for with its place.
type changeList struct {
	files                []ReviewFile
	omitted              int
	additions, deletions int
	asked                *ReviewFile
	askedAt              int
}

// listChanges lists what differs between two trees, limited to paths when
// some are given, and finds the file asked among them, however far down it
// is.
func listChanges(ctx context.Context, dir, from, to, asked string, paths ...string) (changeList, error) {
	w := &changeReader{want: asked}
	args := append(append([]string{}, reviewDiff...), "--raw", "--numstat", "-z", "--end-of-options", from, to, "--")
	args = append(args, literalPaths(paths)...)
	err := runGit(ctx, dir, nil, func(stop func()) io.Writer { w.stop = stop; return w }, args...)
	if err != nil {
		return changeList{}, err
	}
	if w.err == nil && (len(w.rest) > 0 || w.inRaw > 0 || w.inStat > 0 || w.stats != w.raws) {
		w.err = errors.New("it ended in the middle")
	}
	if w.err != nil {
		return changeList{}, fmt.Errorf("the listing of git diff-tree is not understood: %w", w.err)
	}
	return w.list, nil
}

// literalPaths are pathspecs that match these paths and no pattern.
func literalPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, ":(top,literal)"+p)
	}
	return out
}

// changeReader reads the output of git diff-tree --raw --numstat -z as it
// comes: first a raw record per file,
//
//	:<mode> <mode> <object> <object> <letter><score> NUL path NUL [new path NUL]
//
// then, in the same order, a count per file,
//
//	<added> TAB <deleted> TAB path NUL
//	<added> TAB <deleted> TAB NUL old path NUL new path NUL
//
// It keeps reviewMaxFiles of them and counts on, so a change of any size
// costs a bounded amount of memory.
type changeReader struct {
	list changeList
	want string
	stop func()
	err  error

	rest  []byte // the record that has not ended yet
	raws  int
	stats int

	cur    ReviewFile // the raw record that is being read
	inRaw  int        // how many paths of cur are still to come
	inStat int        // how many paths of the count are still to come
}

func (r *changeReader) Write(p []byte) (int, error) {
	n := len(p)
	for r.err == nil && len(p) > 0 {
		i := bytes.IndexByte(p, 0)
		if i < 0 {
			if len(r.rest)+len(p) > reviewRecordBytes {
				r.fail(fmt.Errorf("a record of more than %d bytes", reviewRecordBytes))
				break
			}
			r.rest = append(r.rest, p...)
			break
		}
		r.record(string(append(r.rest, p[:i]...)))
		r.rest, p = r.rest[:0], p[i+1:]
	}
	return n, nil
}

// fail ends the reading and git with it.
func (r *changeReader) fail(err error) {
	r.err = err
	r.stop()
}

func (r *changeReader) record(s string) {
	switch {
	case r.inRaw > 0:
		if r.cur.Op == 'R' && r.inRaw == 2 {
			r.cur.OldPath = s
		} else {
			r.cur.Path = s
		}
		if r.inRaw--; r.inRaw == 0 {
			r.add()
		}
	case r.inStat > 0:
		r.inStat--
	case strings.HasPrefix(s, ":"):
		f := strings.Fields(s)
		if len(f) != 5 {
			r.fail(fmt.Errorf("the record %q", s))
			return
		}
		r.cur, r.inRaw = ReviewFile{Op: f[4][0]}, 1
		switch r.cur.Op {
		case 'A', 'D', 'M':
		case 'R':
			r.inRaw = 2
		case 'T':
			r.cur.Op, r.cur.typeChange = 'M', true
		default:
			r.fail(fmt.Errorf("the change %q", f[4]))
		}
	default:
		add, tail, ok := strings.Cut(s, "\t")
		del, path, ok2 := strings.Cut(tail, "\t")
		if !ok || !ok2 || r.stats >= r.raws {
			r.fail(fmt.Errorf("the record %q", s))
			return
		}
		if path == "" {
			r.inStat = 2
		}
		r.count(add, del)
	}
}

// add takes the file whose raw record has ended.
func (r *changeReader) add() {
	if r.want != "" && r.cur.Path == r.want && r.list.asked == nil {
		f := r.cur
		r.list.asked, r.list.askedAt = &f, r.raws
	}
	if len(r.list.files) < reviewMaxFiles {
		r.list.files = append(r.list.files, r.cur)
	} else {
		r.list.omitted++
	}
	r.raws++
}

// count takes the counts of the next file; a binary one has "-" for both.
func (r *changeReader) count(add, del string) {
	at := r.stats
	r.stats++
	var a, d int
	binary := add == "-" && del == "-"
	if !binary {
		var err, err2 error
		a, err = strconv.Atoi(add)
		d, err2 = strconv.Atoi(del)
		if err != nil || err2 != nil {
			r.fail(fmt.Errorf("the counts %q and %q", add, del))
			return
		}
	}
	r.list.additions += a
	r.list.deletions += d
	if at < len(r.list.files) {
		f := &r.list.files[at]
		f.Additions, f.Deletions, f.Binary = a, d, binary
	}
}

// readPatch reads the patch between the trees and sets the Patch and
// Truncated of files, whose parts begin after the first skip parts of it.
// It returns the parts that were kept, one after the other, at most max
// bytes. A part that does not fit is left out whole, or, with cut, kept up
// to its last line that fits.
func readPatch(ctx context.Context, dir, from, to string, files []ReviewFile, skip, max int, cut bool, paths ...string) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	w := &patchReader{files: files, skip: skip, room: max, cut: cut}
	args := append(append([]string{}, reviewDiff...), "--patch", "--unified=3", "--end-of-options", from, to, "--")
	args = append(args, literalPaths(paths)...)
	err := runGit(ctx, dir, nil, func(stop func()) io.Writer { w.stop = stop; return w }, args...)
	if err != nil {
		return "", err
	}
	w.endFile()
	for i := w.at + 1; i < len(files); i++ {
		files[i].Truncated = true
	}
	// one string, which the files share
	var b strings.Builder
	for _, f := range files {
		b.WriteString(f.Patch)
	}
	all, off := b.String(), 0
	for i := range files {
		n := len(files[i].Patch)
		files[i].Patch = all[off : off+n]
		off += n
	}
	return all, nil
}

// patchHead begins each file's part of a patch. No line of a hunk begins
// so, since each begins with its sign.
const patchHead = "diff --git "

// patchReader takes a patch as it comes and sorts its lines to the files.
type patchReader struct {
	files []ReviewFile
	skip  int // parts still to pass over
	at    int // the file whose part is being read
	left  int // the parts of that file still to come
	begun bool
	room  int // bytes that can still be kept
	cut   bool
	stop  func()
	done  bool
	read  int

	buf  []byte // the part, while it fits
	over bool   // it does not fit
	line []byte // the start of a line that has not ended, for its first bytes
	mid  bool   // the line that is being read began in an earlier write
}

func (w *patchReader) Write(p []byte) (int, error) {
	n := len(p)
	if w.done {
		return n, nil
	}
	if w.read += n; w.read > reviewScanBytes {
		w.finish()
		// the file that was being read is not whole
		w.over = true
		return n, nil
	}
	for len(p) > 0 && !w.done {
		end := bytes.IndexByte(p, '\n') + 1
		whole := end > 0
		if !whole {
			end = len(p)
		}
		chunk := p[:end]
		p = p[end:]
		if w.mid {
			w.keep(chunk)
			w.mid = !whole
			continue
		}
		// a line is told by its first bytes, which may be split
		w.line = append(w.line, chunk...)
		if !whole && len(w.line) < len(patchHead) {
			continue
		}
		if bytes.HasPrefix(w.line, []byte(patchHead)) {
			w.section()
		}
		if !w.done {
			w.keep(w.line)
		}
		w.line = w.line[:0]
		w.mid = !whole
	}
	return n, nil
}

// section begins the next part: of the same file, of the next, or of one
// that is passed over.
func (w *patchReader) section() {
	if w.skip > 0 {
		w.skip--
		return
	}
	if !w.begun {
		w.begun = true
		w.left = w.files[0].sections() - 1
		return
	}
	if w.left > 0 {
		w.left--
		return
	}
	if w.at+1 >= len(w.files) {
		w.finish()
		return
	}
	w.endFile()
	w.at++
	w.left = w.files[w.at].sections() - 1
}

// finish stops git: what is still to come belongs to no file of the list.
func (w *patchReader) finish() {
	w.done = true
	w.stop()
}

func (w *patchReader) keep(b []byte) {
	if !w.begun || w.over {
		return
	}
	if len(w.buf)+len(b) > w.room {
		w.over = true
		if w.cut {
			w.buf = append(w.buf, b[:w.room-len(w.buf)]...)
			w.finish()
		}
		return
	}
	w.buf = append(w.buf, b...)
}

// endFile gives the file at at the part that was read.
func (w *patchReader) endFile() {
	f := &w.files[w.at]
	switch {
	case !w.begun:
		f.Truncated = true
	case w.over && w.cut:
		f.Truncated = true
		if i := bytes.LastIndexByte(w.buf, '\n'); i >= 0 {
			f.Patch = string(w.buf[:i+1])
		}
	case w.over:
		f.Truncated = true
	default:
		f.Patch = string(w.buf)
	}
	w.room -= len(f.Patch)
	w.buf, w.over = w.buf[:0], false
}

// unixMs reads a commit time, seconds since 1970, as milliseconds.
func unixMs(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	return time.Unix(n, 0).UnixMilli(), nil
}
