package devgit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// prepare makes the commits main is to be moved to and returns the last of
// them. They are made in a temporary worktree, whose removal is the
// caller's.
func (m *merge) prepare(ctx context.Context) (string, error) {
	base, err := commonAncestor(ctx, m.path, m.r.Main, m.r.Head)
	if err != nil {
		return "", &MergeError{Reason: MergeBlocked, Text: err.Error(), err: err}
	}
	if m.r.Style == MergeRebase {
		// a rebase drops merge commits, and with them whatever a merge
		// changed by itself, a conflict resolution say
		merges, err := holdsMerges(ctx, m.path, m.r.Main, m.r.Head)
		if err != nil {
			return "", err
		}
		if merges {
			return "", blocked("%s contains merge commits, which rebasing would drop; merge it with devtools merge --squash instead", m.branch)
		}
		if base == m.r.Main {
			return m.r.Head, nil // on top of main already
		}
		if base == m.r.Head {
			return m.r.Main, nil // main has all of it
		}
	} else if base == m.r.Head {
		return "", blocked("%s has all of %s already", m.mainBranch, m.branch)
	}

	dir, err := m.addTemporary(ctx)
	if err != nil {
		return "", err
	}
	g := watchedGit{dir: dir, inFront: m.r.Terminal, limits: watchLimits{sign: signWait}}
	hooks, err := m.hooksPath(ctx, dir)
	if err != nil {
		return "", err
	}
	if m.r.Style == MergeRebase {
		// git passes over a commit whose patch main had once, also when main
		// took it back since. One whose change main has now still falls away.
		if f := m.run(ctx, g, append(hooks, "rebase", "--reapply-cherry-picks", m.r.Main, m.r.Head)...); f != nil {
			return "", m.stopped(ctx, dir, f)
		}
	} else {
		if f := m.run(ctx, g, append(hooks, "merge", "--squash", m.r.Head)...); f != nil {
			return "", m.stopped(ctx, dir, f)
		}
		if n, err := gitLines(ctx, dir, "status", "--porcelain", "--untracked-files=no"); err != nil {
			return "", err
		} else if n == 0 {
			return "", blocked("%s changes nothing that %s does not have", m.branch, m.mainBranch)
		}
		args := []string{"commit", "--quiet"}
		if strings.TrimSpace(m.r.Message) != "" {
			args = append(args, "--file=-")
			g.stdin = strings.NewReader(m.r.Message)
		} else {
			g.editor = true
		}
		if f := m.run(ctx, g, append(hooks, args...)...); f != nil {
			return "", m.stopped(ctx, dir, f)
		}
	}
	tip, err := revParseCommit(ctx, dir, "HEAD")
	if err != nil {
		return "", err
	}
	// a hook can do anything to the temporary worktree
	if _, err := gitSmall(ctx, dir, nil, "merge-base", "--is-ancestor", m.r.Main, tip); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("the prepared commit %.10s is not on top of %s", tip, m.mainBranch)
	}
	return tip, nil
}

// addTemporary adds a worktree at the head of main, on no branch. Its files
// come from git alone: no hook runs for it, since it is nobody's worktree.
func (m *merge) addTemporary(ctx context.Context) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(m.common, mergeDirName, hex.EncodeToString(b[:]))
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	args := slices.Concat(mergeConfig, []string{"-c", "core.hooksPath=/dev/null",
		"worktree", "add", "--quiet", "--detach", "--end-of-options", dir, m.r.Main})
	if _, err := gitSmall(ctx, m.mainPath, nil, args...); err != nil {
		return "", err
	}
	return dir, nil
}

// hooksPath is what git needs to find the hooks in the temporary worktree
// at dir as it finds them in the checkout of main. A core.hooksPath that is
// relative is taken from the top of the worktree, and some tools (husky)
// keep their hooks there in files that are made on installation and not
// committed. The temporary worktree lacks those, and git would pass over
// the hooks without a word; so they are taken from the checkout of main.
func (m *merge) hooksPath(ctx context.Context, dir string) ([]string, error) {
	out, err := gitSmall(ctx, m.mainPath, nil, "config", "--type=path", "--default", "", "--get", "core.hooksPath")
	if err != nil {
		return nil, err
	}
	path := strings.TrimSuffix(out, "\n")
	if path == "" || filepath.IsAbs(path) || exists(filepath.Join(dir, path)) || !exists(filepath.Join(m.mainPath, path)) {
		return nil, nil
	}
	return []string{"-c", "core.hooksPath=" + filepath.Join(m.mainPath, path)}, nil
}

// stopped tells why the preparation in dir stopped: a conflict, when the
// temporary worktree has files that did not merge, or else as failure does.
func (m *merge) stopped(ctx context.Context, dir string, f *gitFailure) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out, _, err := gitBounded(ctx, dir, nil, conflictListBytes, "ls-files", "--unmerged", "-z")
	if err != nil {
		return err
	}
	if out == "" {
		return m.failure(f)
	}
	// the places as the plan told them. A rebase can stop where the branch
	// as a whole would merge, and then the places are those of a commit in
	// between, which the worktree no longer shows: only the files are told.
	conflicts, err := conflictsOf(ctx, m.path, m.r.Main, m.r.Head)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		conflicts = conflictFiles(strings.Split(out, "\x00"))
	}
	return &MergeError{Reason: MergeConflicts, Text: f.Error(), Conflicts: conflicts, err: f.err}
}

// Bounds of the search for conflicts.
const (
	// conflictListBytes bounds the list of files that did not merge: 4 MiB.
	// What is beyond it is not told.
	conflictListBytes = 4 << 20
	// maxConflicts is the most files that are told.
	maxConflicts = 200
	// maxConflictPlaces is the most places of one file.
	maxConflictPlaces = 100
	// maxPlacedFiles is the most files whose places are looked up, which
	// takes three gits each.
	maxPlacedFiles = 50
	// conflictFileBytes is the largest file whose places are looked up.
	conflictFileBytes = 1 << 20
)

// conflictsOf is what a three-way merge of head into main leaves in
// conflict, nil when it leaves nothing. It writes objects and nothing else.
func conflictsOf(ctx context.Context, dir, main, head string) ([]MergeConflict, error) {
	out := &limitWriter{max: conflictListBytes}
	said := &tailWriter{max: saidBytes}
	err := runGitTo(ctx, dir, nil, nil, func(stop func()) io.Writer { out.stop = stop; return out }, said,
		"-c", "merge.conflictStyle=merge", "merge-tree", "--write-tree", "--messages", "-z", main, head)
	if err == nil && !out.over {
		return nil, nil
	}
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, fmt.Errorf("git merge-tree: %w: %s", err, said)
	}
	// <tree> NUL, then a record per file and side,
	// "<mode> <object> <stage> TAB <path>" NUL, an empty record, and the
	// messages: "<n>" NUL, n paths, the type and the text, each with a NUL.
	records := strings.Split(string(out.buf), "\x00")
	tree := records[0]
	end := slices.Index(records, "")
	if end < 0 {
		end = len(records)
	}
	files := records[min(1, end):end]
	conflicts := conflictFiles(files)
	at := map[string]int{}
	for i, c := range conflicts {
		at[c.File] = i
	}
	for i := end + 1; i < len(records); {
		n, err := strconv.Atoi(records[i])
		if err != nil || n < 0 || i+n+2 >= len(records) {
			break
		}
		if strings.Contains(records[i+n+1], "binary") {
			for _, p := range records[i+1 : i+1+n] {
				if j, ok := at[p]; ok {
					conflicts[j].Kind = "binary"
				}
			}
		} else if strings.Contains(records[i+n+1], "rename") {
			for _, p := range records[i+1 : i+1+n] {
				if j, ok := at[p]; ok && conflicts[j].Kind != "content" && conflicts[j].Kind != "add" {
					conflicts[j].Kind = "rename"
				}
			}
		}
		i += n + 3
	}
	theirs := map[string]string{} // the object of the branch's side
	for _, rec := range files {
		if info, path, ok := strings.Cut(rec, "\t"); ok {
			if f := strings.Fields(info); len(f) == 3 && f[2] == "3" {
				theirs[path] = f[1]
			}
		}
	}
	placed := 0
	for i := range conflicts {
		c := &conflicts[i]
		if c.Kind != "content" && c.Kind != "add" || theirs[c.File] == "" || placed == maxPlacedFiles {
			continue
		}
		placed++
		if c.Lines, err = conflictPlaces(ctx, dir, tree+":"+c.File, theirs[c.File], main, head); err != nil {
			return nil, err
		}
	}
	return conflicts, nil
}

// conflictFiles reads the unmerged entries of an index, as git ls-files -u
// -z and git merge-tree write them, into one conflict per file. Which sides
// have the file says the kind: the common one is stage 1, main 2, the
// branch 3.
func conflictFiles(records []string) []MergeConflict {
	var out []MergeConflict
	stages := map[string]int{}
	var order []string
	for _, rec := range records {
		info, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(info)
		if !ok || len(f) != 3 {
			continue
		}
		stage, err := strconv.Atoi(f[2])
		if err != nil || stage < 1 || stage > 3 {
			continue
		}
		if _, ok := stages[path]; !ok {
			if len(order) == maxConflicts {
				break
			}
			order = append(order, path)
		}
		stages[path] |= 1 << stage
	}
	for _, path := range order {
		kind := "rename"
		switch stages[path] {
		case 1<<1 | 1<<2 | 1<<3:
			kind = "content"
		case 1<<2 | 1<<3:
			kind = "add"
		case 1<<1 | 1<<2, 1<<1 | 1<<3:
			kind = "delete"
		}
		out = append(out, MergeConflict{File: path, Kind: kind})
	}
	return out
}

// conflictPlaces finds the conflicts of a file in the branch's version of
// it, the one that lies in the worktree. merged names the file as the merge
// left it, with its markers, and theirs the object of the branch's version.
// The merged file with the branch's side of every conflict is as good as
// the branch's version around the conflicts; what main changed elsewhere
// moves its lines, by as much as a diff between the two says.
func conflictPlaces(ctx context.Context, dir, merged, theirs, main, head string) ([][2]int, error) {
	text, cut, err := gitBounded(ctx, dir, nil, conflictFileBytes, "cat-file", "blob", "--end-of-options", merged)
	if ctx.Err() != nil {
		return nil, err
	}
	if err != nil || cut {
		return nil, nil // a link or a submodule, or too large
	}
	side, places := branchSide(text, main, head)
	if len(places) == 0 {
		return nil, nil
	}
	var name bytes.Buffer
	if err := runGitWith(ctx, dir, nil, strings.NewReader(side), func(func()) io.Writer { return &name }, "hash-object", "-w", "--stdin"); err != nil {
		return nil, err
	}
	diff, cut, err := gitBounded(ctx, dir, nil, 4*conflictFileBytes, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "-U0",
		"--inter-hunk-context=0", strings.TrimSpace(name.String()), theirs)
	if err != nil || cut {
		return nil, err
	}
	moves := readMoves(diff)
	for i, p := range places {
		if p[0] > p[1] { // the branch has no line there: the one that follows
			p[1] = p[0]
		}
		p[0], p[1] = moves.line(p[0], false), moves.line(p[1], true)
		places[i] = [2]int{max(p[0], 1), max(p[0], p[1], 1)}
	}
	return places, nil
}

// branchSide is a merged file with the branch's side of each conflict in
// its place, and where those sides are in it: lines from 1, an empty side
// with an end before its start. The markers are those git writes for a
// merge of head into main; other lines that look like markers are text.
func branchSide(text, main, head string) (string, [][2]int) {
	var b strings.Builder
	var places [][2]int
	line := 1 // of what is written
	size := 0 // of the markers of the conflict that is being read, 0 outside
	second := false
	for _, l := range strings.SplitAfter(text, "\n") {
		if l == "" {
			continue
		}
		bare := strings.TrimRight(l, "\r\n")
		switch {
		case size == 0:
			if rest := strings.TrimLeft(bare, "<"); len(rest) < len(bare) && strings.HasPrefix(rest, " "+main) {
				size, second = len(bare)-len(rest), false
				places = append(places, [2]int{line, line - 1})
				continue
			}
		case !second:
			if bare == strings.Repeat("=", size) {
				second = true
			}
			continue
		default:
			if strings.HasPrefix(bare, strings.Repeat(">", size)+" "+head) {
				size = 0
				continue
			}
			places[len(places)-1][1] = line
		}
		b.WriteString(l)
		line++
	}
	if len(places) > maxConflictPlaces {
		places = places[:maxConflictPlaces]
	}
	return b.String(), places
}

// lineMoves are the hunks of a diff without context: where lines of the old
// text are in the new one.
type lineMoves [][4]int // old start and count, new start and count

func readMoves(diff string) lineMoves {
	var out lineMoves
	for _, l := range strings.Split(diff, "\n") {
		rest, ok := strings.CutPrefix(l, "@@ -")
		if !ok {
			continue
		}
		old, rest, _ := strings.Cut(rest, " +")
		now, _, _ := strings.Cut(rest, " @@")
		var h [4]int
		for i, s := range []string{old, now} {
			start, count, ok := strings.Cut(s, ",")
			h[2*i], _ = strconv.Atoi(start)
			h[2*i+1] = 1
			if ok {
				h[2*i+1], _ = strconv.Atoi(count)
			}
		}
		out = append(out, h)
	}
	return out
}

// line is where line n of the old text is in the new one. A line that is
// not there is where its hunk is: its first line, or with last its last.
func (m lineMoves) line(n int, last bool) int {
	by := 0
	for _, h := range m {
		// a hunk that only adds names the line it comes after
		if h[1] == 0 && n <= h[0] || h[1] > 0 && n < h[0] {
			break
		}
		if h[1] > 0 && n < h[0]+h[1] {
			if last {
				return h[2] + max(h[3]-1, 0)
			}
			return h[2]
		}
		by = h[2] + h[3] - h[0] - h[1]
		// the start of an empty side is the line before it
		if h[1] == 0 {
			by--
		}
		if h[3] == 0 {
			by++
		}
	}
	return n + by
}
