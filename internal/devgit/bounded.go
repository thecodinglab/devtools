package devgit

import (
	"bufio"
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
	"sync/atomic"
	"syscall"
	"time"
)

// This file holds the git operations of devtools ai: the tools a model calls
// and the host that serves them. Unlike the functions of git.go, which the
// CLI runs in front of the user, every one of these takes a context, which
// kills git once it is done, and bounds what it keeps of git's output:
//
//   - stdout is kept up to a limit stated at each call; one byte more marks
//     the output truncated and kills git, so a runaway diff costs at most the
//     limit in memory and is not left running;
//   - stderr is kept up to stderrBytes, for the error message only;
//   - every revision a caller supplies goes after --end-of-options, and one
//     that begins with '-' is refused before git runs, so it can never be
//     read as an option.
//
// The old functions are left as they are: the CLI uses them, and they wait
// on git without a bound by design.

// Bounds of the output kept from git.
const (
	// DiffDefaultBytes is the patch a Diff keeps when its caller names no
	// bound: 32 KiB, the default max_bytes of the tools (plan section 9).
	DiffDefaultBytes = 32 << 10
	// DiffMaxBytes is the most patch a Diff keeps whatever its caller asks
	// for: 256 KiB, the largest max_bytes of the tools.
	DiffMaxBytes = 256 << 10
	// diffStatBytes bounds the --stat of a Diff on its own, at 16 KiB, so
	// a change to thousands of files cannot crowd out the patch.
	diffStatBytes = 16 << 10
	// smallBytes bounds the output of a git whose answer is a line or a
	// few, an object name, a branch or a count. More than 64 KiB of it is
	// not an answer and is an error rather than a cut.
	smallBytes = 64 << 10
	// stderrBytes is the most of git's stderr kept for an error message:
	// 4 KiB, enough for any message git writes about one failure.
	stderrBytes = 4 << 10
	// indexCopyBytes bounds the copy of a worktree's index a Snapshot
	// starts from, at 256 MiB, several times the index of the largest
	// repositories. A larger index makes the Snapshot an error: starting
	// from no index instead would lose the tracked files that an ignore
	// rule now matches, which `git add -A` adds only when the index names
	// them.
	indexCopyBytes = 256 << 20
	// indexCopyChunk is how much of the index is copied between two looks
	// at the context: 1 MiB.
	indexCopyChunk = 1 << 20
	// waitDelay is how long a git that was killed, or that exited, may
	// keep its output open through a child that left its process group
	// before the pipes are closed under it: 2 s.
	waitDelay = 2 * time.Second
	// rollbackTimeout bounds the git that takes back a branch a cancelled
	// AddWorktreeContext made, which runs after the caller's context has
	// ended: 10 s, far more than deleting one ref takes.
	rollbackTimeout = 10 * time.Second
)

// BaseKind names what a diff of a worktree is taken against.
type BaseKind string

const (
	// BaseMain is the merge-base of HEAD and the project's default branch:
	// what the worktree changed since it left the branch origin's HEAD
	// names, or else main or master.
	BaseMain BaseKind = "main"
	// BaseUpstream is the merge-base of HEAD and the branch's upstream:
	// what has not been pushed.
	BaseUpstream BaseKind = "upstream"
	// BaseUncommitted is HEAD itself: what is not committed.
	BaseUncommitted BaseKind = "uncommitted"
)

// DiffResult is a diff between two tree-ishes. Stat and Patch are cut to
// their bounds, at a line end where there is one: StatTruncated and
// PatchTruncated say which was, and Truncated that either was. Files,
// Insertions and Deletions come from --shortstat and are always the whole
// diff's, cut or not.
type DiffResult struct {
	Stat           string
	Patch          string
	Files          int
	Insertions     int
	Deletions      int
	Truncated      bool
	StatTruncated  bool
	PatchTruncated bool
}

// repoLocatingEnv are the variables that would point a git at another
// repository, index or object store than the directory it runs in. They
// are dropped from what a bounded git inherits: a host started from a git
// hook, say, must not diff the hook's repository instead of the worktree.
var repoLocatingEnv = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE", "GIT_PREFIX",
	"GIT_OPTIONAL_LOCKS", "GIT_TERMINAL_PROMPT",
	// not the repository's place, but whose child a git takes itself for
	// (gitWatch)
	"GIT_TRACE2_PARENT_SID",
}

// boundedEnv is the environment of a bounded git: this process's, without
// repoLocatingEnv, with GIT_OPTIONAL_LOCKS=0, so that a read such as status
// never takes index.lock in the user's worktree to refresh it, with
// GIT_TERMINAL_PROMPT=0, so that git never waits on a terminal nobody
// watches, and with extra last.
func boundedEnv(extra []string) []string {
	return append(append(plainEnv(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0"), extra...)
}

// plainEnv is this process's environment without repoLocatingEnv.
func plainEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, d := range repoLocatingEnv {
			if name == d {
				drop = true
			}
		}
		if !drop {
			env = append(env, kv)
		}
	}
	return env
}

// limitWriter keeps the first max bytes written to it. A write past max is
// accepted and dropped, over is set, and stop is called once, which kills
// the git writing. Its methods are called by the one goroutine of exec that
// copies a stream, and its fields are read after Wait, which orders them.
type limitWriter struct {
	buf  []byte
	max  int
	over bool
	stop func()
}

func (w *limitWriter) Write(p []byte) (int, error) {
	room := w.max - len(w.buf)
	if len(p) <= room {
		w.buf = append(w.buf, p...)
		return len(p), nil
	}
	if room > 0 {
		w.buf = append(w.buf, p[:room]...)
	}
	if !w.over {
		w.over = true
		if w.stop != nil {
			w.stop()
		}
	}
	return len(p), nil
}

// lineCounter counts the line ends written to it and keeps nothing, so a
// listing of any length costs no memory.
type lineCounter struct{ lines int }

func (c *lineCounter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			c.lines++
		}
	}
	return len(p), nil
}

// runGit runs git with args in dir under ctx, with boundedEnv(extraEnv).
// Its stdout goes to the writer sink makes; sink is handed a stop function
// that kills git, and once stop was called git's exit status is not an
// error, since the kill caused it. A ctx that is done before git starts or
// while it runs gives ctx's error, wrapped, and nothing of the output is to
// be used. Otherwise a failing git gives an error with at most stderrBytes
// of its stderr.
//
// git runs in a process group of its own, and nothing left in that group
// outlives the call: when ctx ends or stop is called the group is killed,
// and when git ends by itself whatever it left behind in the group, a
// hook's or an alias's background child, is killed then. Each kill is
// sent while git has ended at most and is not reaped yet (waitExited),
// so the group's id cannot have been given to another process. A child
// that left the group (setsid) is out of reach; it may hold git's pipes
// open for waitDelay after git ended, and then they are closed under it.
func runGit(ctx context.Context, dir string, extraEnv []string, sink func(stop func()) io.Writer, args ...string) error {
	return runGitWith(ctx, dir, extraEnv, nil, sink, args...)
}

// runGitWith is runGit with stdin as git's standard input; nil is none
// (the null device).
func runGitWith(ctx context.Context, dir string, extraEnv []string, stdin io.Reader, sink func(stop func()) io.Writer, args ...string) error {
	stderr := &limitWriter{max: stderrBytes}
	err := runGitTo(ctx, dir, extraEnv, stdin, sink, stderr, args...)
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	msg := strings.TrimSpace(string(stderr.buf))
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
}

// runGitTo is runGitWith with git's stderr going to stderr, and with the
// *exec.ExitError of a git that failed as it is, for a caller that reads
// the exit status or keeps the messages in its own way.
func runGitTo(ctx context.Context, dir string, extraEnv []string, stdin io.Reader, sink func(stop func()) io.Writer, stderr io.Writer, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stopped atomic.Bool
	stop := func() {
		stopped.Store(true)
		cancel()
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = boundedEnv(extraEnv)
	cmd.Stdin = stdin
	cmd.Stdout = sink(stop)
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	group := cmd.Process.Pid
	killGroup := func() { _ = syscall.Kill(-group, syscall.SIGKILL) }
	ended := make(chan bool, 1)
	go func() { ended <- waitExited(group) }()
	var known bool
	select {
	case <-runCtx.Done():
		killGroup()
		known = <-ended
	case known = <-ended:
	}
	var err error
	if known {
		// git has ended and is not reaped: its group id is still its own
		killGroup()
		err = cmd.Wait()
	} else {
		// the end of git could not be awaited without reaping it: the
		// group is killed when ctx ends before Wait returns, which is what
		// exec's own Cancel does, with its small window between the
		// reaping and the end of the watch
		waited := make(chan struct{})
		go func() {
			select {
			case <-runCtx.Done():
				killGroup()
			case <-waited:
			}
		}()
		err = cmd.Wait()
		close(waited)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	if stopped.Load() || err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return err
	}
	return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

// gitBounded runs git and keeps at most max bytes of its stdout. truncated
// says that git wrote more, and git was killed when it did.
func gitBounded(ctx context.Context, dir string, extraEnv []string, max int, args ...string) (string, bool, error) {
	var w *limitWriter
	err := runGit(ctx, dir, extraEnv, func(stop func()) io.Writer {
		w = &limitWriter{max: max, stop: stop}
		return w
	}, args...)
	if err != nil {
		return "", false, err
	}
	return string(w.buf), w.over, nil
}

// gitSmall runs a git whose answer is short. More than smallBytes of stdout
// is an error, never a cut answer.
func gitSmall(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	out, truncated, err := gitBounded(ctx, dir, extraEnv, smallBytes, args...)
	if err != nil {
		return "", err
	}
	if truncated {
		return "", fmt.Errorf("git %s: more than %d bytes of output", strings.Join(args, " "), smallBytes)
	}
	return out, nil
}

// gitLines runs git and counts the lines of its stdout without keeping
// them, so the count is whole however long the listing is.
func gitLines(ctx context.Context, dir string, args ...string) (int, error) {
	var c lineCounter
	err := runGit(ctx, dir, nil, func(func()) io.Writer { return &c }, args...)
	return c.lines, err
}

// refuseOption refuses a revision or name that begins with '-': on argv it
// could be read as an option. --end-of-options guards the revisions as
// well; this refusal gives the caller a plain error and keeps names that
// go where --end-of-options cannot, such as the argument of -b, safe too.
func refuseOption(kind, value string) error {
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("%s must not begin with '-': %q", kind, value)
	}
	return nil
}

// Snapshot writes the worktree's current files into a tree and returns its
// name: tracked files as they are on disk and untracked files that are not
// ignored, as `git add -A` would stage them. It does so in a copy of the
// worktree's index, under os.TempDir in a directory of mode 0700 with the
// copy at mode 0600, which is removed afterwards. Only unreachable objects
// are written to the repository; its index, refs, HEAD and files are left
// as they were. The one exception is git's own: of a split index
// (core.splitIndex) every git that reads it, `git status` and `git
// ls-files` as well, sets the modification time of its shared part
// (.git/sharedindex.*) to now, to keep it from expiring, and so does the
// read of the copy; the part's content is left as it was. No hook of the
// repository runs, nor its filesystem monitor; the clean filters of its
// .gitattributes do, as on any git add (snapshotConfig).
//
// The copy keeps the stat cache of the real index, so git hashes only
// what changed, and its modification time, which git compares with the
// entries' to tell which of them it cannot trust (racily clean ones): a
// copy that were newer would make an edit in the same instant as the
// index's last write look clean. Of the flags of its entries the copy
// loses assume-unchanged (clearAssumed), which would make git add -A pass
// over the edits of the files that carry it; skip-worktree stays, as the
// file of such an entry is not on disk by design (a sparse checkout) and
// is no deletion. A worktree without an index, a fresh repository, starts
// from none. An index that is not a regular file, or that is larger than
// indexCopyBytes, is an error.
func Snapshot(ctx context.Context, worktree string) (string, error) {
	tree, _, err := snapshot(ctx, worktree, indexCopyBytes)
	return tree, err
}

// SnapshotTop is Snapshot, which also returns the top level of the
// worktree git took the snapshot of (TopLevel): the identity of the
// repository the tree belongs to, which for a directory in a nested
// repository or a submodule is not the worktree around it.
func SnapshotTop(ctx context.Context, worktree string) (tree, top string, err error) {
	return snapshot(ctx, worktree, indexCopyBytes)
}

// TopLevel is the top level of the worktree git finds from dir, as git
// names it (rev-parse --show-toplevel, symbolic links resolved). It is
// where git looks for the repository, which need not be dir's own: from a
// directory whose .git git does not take for a repository (a .git holding
// a HEAD and nothing else, say) git goes on to the directories above it.
func TopLevel(ctx context.Context, dir string) (string, error) {
	out, err := gitSmall(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top := strings.TrimSuffix(out, "\n")
	if top == "" || !filepath.IsAbs(top) {
		return "", fmt.Errorf("git rev-parse --show-toplevel: no top level of %s", dir)
	}
	return top, nil
}

// snapshot is SnapshotTop with the bound of the index copy given, which a
// test sets low.
func snapshot(ctx context.Context, worktree string, indexLimit int64) (tree, top string, err error) {
	top, err = TopLevel(ctx, worktree)
	if err != nil {
		return "", "", err
	}
	out, err := gitSmall(ctx, worktree, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", "", err
	}
	index := strings.TrimSpace(out)
	if !filepath.IsAbs(index) {
		index = filepath.Join(worktree, index)
	}
	dir, err := os.MkdirTemp("", "devtools-snapshot-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)
	// git writes the index through index.lock beside it and renames it,
	// which is why the copy has a directory of its own
	tmpIndex := filepath.Join(dir, "index")
	if err := copyIndex(ctx, index, tmpIndex, indexLimit); err != nil {
		return "", "", err
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIndex}
	if err := clearAssumed(ctx, top, env, filepath.Join(dir, "assumed")); err != nil {
		return "", "", err
	}
	if _, err := gitSmall(ctx, worktree, env, slices.Concat(snapshotConfig, []string{"add", "-A"})...); err != nil {
		return "", "", err
	}
	out, err = gitSmall(ctx, worktree, env, slices.Concat(snapshotConfig, []string{"write-tree"})...)
	if err != nil {
		return "", "", err
	}
	tree = strings.TrimSpace(out)
	if tree == "" {
		return "", "", errors.New("git write-tree: no tree")
	}
	return tree, top, nil
}

// clearAssumed clears the assume-unchanged flag of every entry of the
// index env names (the copy of a snapshot), run in top: git ls-files -v
// lists the entries that carry it with a lower-case tag (both gits run
// with snapshotConfig, as ls-files would start the filesystem monitor
// too), their paths are
// written to the file list as they stream, NUL-terminated, never held in
// memory, and git update-index --no-assume-unchanged reads them from
// there. The list is no larger than the index, which copyIndex bounds;
// with no such entry update-index does not run.
func clearAssumed(ctx context.Context, top string, env []string, list string) error {
	f, err := os.OpenFile(list, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	w := &assumedWriter{out: bufio.NewWriter(f)}
	err = runGit(ctx, top, env, func(func()) io.Writer { return w }, slices.Concat(snapshotConfig, []string{"ls-files", "-v", "-z"})...)
	if err == nil {
		err = w.out.Flush()
	}
	if err != nil || w.paths == 0 {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return runGitWith(ctx, top, env, f, func(func()) io.Writer { return io.Discard },
		slices.Concat(snapshotConfig, []string{"update-index", "--no-assume-unchanged", "-z", "--stdin"})...)
}

// assumedWriter takes the output of git ls-files -v -z, entries of a tag
// letter, a space and a path, each ended by a NUL, and writes to out the
// path, NUL included, of each entry whose tag is lower case: those marked
// assume-unchanged. An entry may be split across writes; at is how far
// into the current one the writes have got.
type assumedWriter struct {
	out   *bufio.Writer
	at    int
	keep  bool
	paths int
	err   error
}

func (w *assumedWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		switch {
		case w.at == 0:
			w.keep = 'a' <= b && b <= 'z'
		case w.at >= 2 && w.keep && w.err == nil:
			w.err = w.out.WriteByte(b)
		}
		w.at++
		if b == 0 {
			if w.keep && w.at > 2 {
				w.paths++
			}
			w.at = 0
		}
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}

// snapshotConfig is the configuration the gits of a snapshot that read or
// write the copy of the index run with, ahead of their command, and each
// setting keeps what that read or write would otherwise start out of the
// repository and the worktree:
//   - core.splitIndex=false: a split index would write its shared part
//     into the repository (.git/sharedindex.*) and expire old ones there,
//     so the copy is written whole, whatever the repository says;
//   - core.hooksPath=/dev/null: git runs the post-index-change hook on
//     every index it writes, the copy's too, and a hook may do anything
//     to the worktree; under /dev/null no hook is found;
//   - core.fsmonitor=false: a filesystem monitor is a hook of its own, or
//     git's daemon, which git would start; without one git compares the
//     stat of every tracked file instead, which is slower but the same
//     answer.
//
// The clean filters of .gitattributes (filter.<driver>.clean, Git LFS's
// among them) do run: they make the blob git add -A would store, which is
// what the snapshot is compared with, and they run as on any git add.
var snapshotConfig = []string{"-c", "core.splitIndex=false", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}

// copyIndex copies the index at from to a new file at to of mode 0600 and
// gives the copy the modification time of the original, as the opened
// file states it. A missing index leaves no file at to, which git reads as
// an empty index. The index is opened without blocking, so a FIFO or a
// device in its place cannot stall the call, and anything but a regular
// file is an error; so is an index of more than limit bytes, before or
// while it is copied. ctx is looked at before each indexCopyChunk.
func copyIndex(ctx context.Context, from, to string, limit int64) error {
	src, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("the index %s is not a regular file", from)
	}
	tooLarge := fmt.Errorf("the index %s is larger than the %d bytes a snapshot copies", from, limit)
	if info.Size() > limit {
		return tooLarge
	}
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var n int64
	for err == nil && n <= limit {
		if err = ctx.Err(); err != nil {
			break
		}
		var m int64
		m, err = io.CopyN(dst, src, min(indexCopyChunk, limit+1-n))
		n += m
		if err == io.EOF {
			err = nil
			break
		}
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > limit {
		return tooLarge
	}
	return os.Chtimes(to, time.Time{}, info.ModTime())
}

// ResolveBase names the commit a diff of the worktree is taken against, as
// kind says. BaseMain takes the default branch to be the one origin's HEAD
// points to (refs/remotes/origin/HEAD, which a clone records), then main,
// then master, and looks for each as refs/heads/<branch>, then as
// refs/remotes/origin/<branch>; a worktree with none of them is an error.
// BaseUpstream takes the branch's upstream as StatusContext does
// (upstreamOf): the configured one, else origin/<branch>; it is an error
// for a branch with neither, and for a detached HEAD without a configured
// one.
func ResolveBase(ctx context.Context, worktree string, kind BaseKind) (string, error) {
	_, commit, err := ResolveBaseRef(ctx, worktree, kind)
	return commit, err
}

// ResolveBaseRef is ResolveBase, which also names the ref the base was
// found from, as git would take it back: for BaseMain the default branch
// it found, local ("main") or on origin ("origin/main", "origin/release"); for BaseUpstream
// the branch's upstream as git abbreviates it ("origin/feature"); for
// BaseUncommitted "HEAD". A harness that computes a diff itself is given
// the ref, where the commit is a moment's answer that a fetch moves on.
// The ref never begins with '-'; an upstream whose name would is an
// error.
func ResolveBaseRef(ctx context.Context, worktree string, kind BaseKind) (ref, commit string, err error) {
	switch kind {
	case BaseUncommitted:
		commit, err = revParseCommit(ctx, worktree, "HEAD")
		if err != nil {
			return "", "", err
		}
		return "HEAD", commit, nil
	case BaseMain:
		branches := []string{"main", "master"}
		if head, err := originHead(ctx, worktree); err != nil {
			return "", "", err
		} else if head != "" {
			branches = []string{head}
			for _, b := range []string{"main", "master"} {
				if b != head {
					branches = append(branches, b)
				}
			}
		}
		for _, branch := range branches {
			for _, full := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
				if _, err := revParseCommit(ctx, worktree, full); err != nil {
					if ctx.Err() != nil {
						return "", "", err
					}
					continue
				}
				commit, err = mergeBase(ctx, worktree, full)
				if err != nil {
					return "", "", err
				}
				return strings.TrimPrefix(strings.TrimPrefix(full, "refs/heads/"), "refs/remotes/"), commit, nil
			}
		}
		return "", "", fmt.Errorf("no default branch in %s: expected %s, local or on origin", worktree, strings.Join(branches, " or "))
	case BaseUpstream:
		out, err := gitSmall(ctx, worktree, nil, "branch", "--show-current")
		if err != nil {
			return "", "", err
		}
		ref, rev, err := upstreamOf(ctx, worktree, strings.TrimSpace(out))
		if err != nil {
			return "", "", err
		}
		if ref == "" {
			return "", "", fmt.Errorf("the branch of %s has no upstream", worktree)
		}
		if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\n\r") {
			return "", "", fmt.Errorf("the upstream of %s has the name %q, which is not taken", worktree, ref)
		}
		commit, err = mergeBase(ctx, worktree, rev)
		if err != nil {
			return "", "", err
		}
		return ref, commit, nil
	default:
		return "", "", fmt.Errorf("unknown base %q: expected main, upstream or uncommitted", kind)
	}
}

// upstreamOf is the upstream of the checked-out branch of dir, as git
// abbreviates it ("origin/feature"), and the revision that names it for
// git: the branch's configured upstream (@{upstream}), else, for a branch
// that tracks nothing, origin/<branch> when refs/remotes/origin/<branch>
// exists, which is where a branch pushed without -u went (and what Status
// takes for one). Both are "" for none, and for branch "", a detached
// HEAD, there is none but a configured one. StatusContext and
// ResolveBaseRef share it, so that the upstream worktrees_list counts
// against is the one worktree_diff diffs from. Only ctx's end is an error.
func upstreamOf(ctx context.Context, dir, branch string) (name, rev string, err error) {
	out, err := gitSmall(ctx, dir, nil, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	switch {
	case ctx.Err() != nil:
		return "", "", ctx.Err()
	case err == nil && strings.TrimSpace(out) != "":
		return strings.TrimSpace(out), "@{upstream}", nil
	case branch == "":
		return "", "", nil
	}
	full := "refs/remotes/origin/" + branch
	if _, err := gitSmall(ctx, dir, nil, "show-ref", "--verify", "--quiet", full); err != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", nil
	}
	return "origin/" + branch, full, nil
}

// originHead is the branch origin's HEAD points to, as the clone recorded
// it in the symbolic ref refs/remotes/origin/HEAD ("release" for
// refs/remotes/origin/release), or "" when there is no such ref, when it is
// not symbolic, or when it points outside refs/remotes/origin/ or at a name
// that begins with '-'. Only ctx's end is an error.
func originHead(ctx context.Context, dir string) (string, error) {
	out, err := gitSmall(ctx, dir, nil, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", err
		}
		return "", nil
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(out), "refs/remotes/origin/")
	if !ok || branch == "" || branch == "HEAD" || strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, "\n\r") {
		return "", nil
	}
	return branch, nil
}

// revParseCommit names the commit rev peels to, or errs when rev names
// none. rev goes after --end-of-options.
func revParseCommit(ctx context.Context, dir, rev string) (string, error) {
	if err := refuseOption("revision", rev); err != nil {
		return "", err
	}
	out, err := gitSmall(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// revParseTree names the tree rev peels to, an object id that no later
// ref update changes, or errs when rev names none. rev goes after
// --end-of-options.
func revParseTree(ctx context.Context, dir, rev string) (string, error) {
	out, err := gitSmall(ctx, dir, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{tree}")
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("%q names no tree: %w", rev, err)
	}
	tree := strings.TrimSpace(out)
	if tree == "" {
		return "", fmt.Errorf("%q names no tree", rev)
	}
	return tree, nil
}

// mergeBase is the best common ancestor of HEAD and rev.
func mergeBase(ctx context.Context, dir, rev string) (string, error) {
	out, err := gitSmall(ctx, dir, nil, "merge-base", "--end-of-options", "HEAD", rev)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(out)
	if base == "" {
		return "", fmt.Errorf("HEAD and %s have no common ancestor", rev)
	}
	return base, nil
}

// Diff is the diff from one tree-ish to another, commits or trees such as
// a Snapshot's, run in worktree with renames found (-M) and without colour,
// external diff programs or textconv filters. Patch keeps at most max
// bytes: a max of zero or less means DiffDefaultBytes and one above
// DiffMaxBytes means DiffMaxBytes. Stat keeps at most 16 KiB. Totals are
// whole.
func Diff(ctx context.Context, worktree, from, to string, max int) (DiffResult, error) {
	if from == "" || to == "" {
		return DiffResult{}, errors.New("a diff needs two tree-ishes")
	}
	if err := refuseOption("revision", from); err != nil {
		return DiffResult{}, err
	}
	if err := refuseOption("revision", to); err != nil {
		return DiffResult{}, err
	}
	if max <= 0 {
		max = DiffDefaultBytes
	}
	if max > DiffMaxBytes {
		max = DiffMaxBytes
	}
	// the patch, the stat and the totals are three gits; each side is
	// named by its tree's object id, resolved once, so that a branch that
	// moves between them cannot make them describe different diffs
	fromTree, err := revParseTree(ctx, worktree, from)
	if err != nil {
		return DiffResult{}, err
	}
	toTree, err := revParseTree(ctx, worktree, to)
	if err != nil {
		return DiffResult{}, err
	}
	diff := func(format string) []string {
		return []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", format, "--end-of-options", fromTree, toTree, "--"}
	}
	var r DiffResult
	patch, patchCut, err := gitBounded(ctx, worktree, nil, max, diff("--patch")...)
	if err != nil {
		return DiffResult{}, err
	}
	stat, statCut, err := gitBounded(ctx, worktree, nil, diffStatBytes, diff("--stat")...)
	if err != nil {
		return DiffResult{}, err
	}
	short, err := gitSmall(ctx, worktree, nil, diff("--shortstat")...)
	if err != nil {
		return DiffResult{}, err
	}
	r.Patch = cutAtLineEnd(patch, patchCut)
	r.Stat = cutAtLineEnd(stat, statCut)
	r.StatTruncated, r.PatchTruncated = statCut, patchCut
	r.Truncated = patchCut || statCut
	r.Files, r.Insertions, r.Deletions, err = parseShortstat(short)
	if err != nil {
		return DiffResult{}, err
	}
	return r, nil
}

// cutAtLineEnd drops the partial last line of an output that was cut, so
// that a cut never splits a line or a character; an output without a line
// end is kept as it is.
func cutAtLineEnd(s string, cut bool) string {
	if !cut {
		return s
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[:i+1]
	}
	return s
}

// parseShortstat reads the one line of --shortstat, such as
// " 3 files changed, 10 insertions(+), 2 deletions(-)", where either of
// the last two parts may be missing. An empty output is an empty diff.
func parseShortstat(s string) (files, insertions, deletions int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, 0, nil
	}
	for _, part := range strings.Split(s, ",") {
		fields := strings.Fields(part)
		if len(fields) < 2 {
			return 0, 0, 0, fmt.Errorf("unexpected shortstat: %q", s)
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil {
			return 0, 0, 0, fmt.Errorf("unexpected shortstat: %q", s)
		}
		switch {
		case strings.HasPrefix(fields[1], "file"):
			files = n
		case strings.HasPrefix(fields[1], "insertion"):
			insertions = n
		case strings.HasPrefix(fields[1], "deletion"):
			deletions = n
		default:
			return 0, 0, 0, fmt.Errorf("unexpected shortstat: %q", s)
		}
	}
	return files, insertions, deletions, nil
}

// StatusContext is Status under a context with bounded output: each answer
// git gives is at most smallBytes, and the changes are counted as git
// lists them without being kept, so the count is whole at any size.
func StatusContext(ctx context.Context, path string) (WorktreeStatus, error) {
	out, err := gitSmall(ctx, path, nil, "branch", "--show-current")
	if err != nil {
		return WorktreeStatus{}, err
	}
	status := WorktreeStatus{Branch: strings.TrimSpace(out)}
	if status.Branch == "" {
		out, err := gitSmall(ctx, path, nil, "rev-parse", "--short", "HEAD")
		if err != nil {
			return WorktreeStatus{}, err
		}
		status.Branch = "HEAD@" + strings.TrimSpace(out)
		status.Detached = true
	}

	changes, err := gitLines(ctx, path, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return WorktreeStatus{}, err
	}
	status.Changes = changes
	status.Dirty = changes > 0

	var branch, rev string
	if !status.Detached {
		branch = status.Branch
	}
	if status.Upstream, rev, err = upstreamOf(ctx, path, branch); err != nil {
		return WorktreeStatus{}, err
	}
	status.HasUpstream = status.Upstream != ""
	if !status.HasUpstream {
		return status, nil
	}
	out, err = gitSmall(ctx, path, nil, "rev-list", "--left-right", "--count", "--end-of-options", "HEAD..."+rev)
	if err != nil {
		return WorktreeStatus{}, err
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return WorktreeStatus{}, fmt.Errorf("unexpected ahead/behind output: %q", strings.TrimSpace(out))
	}
	if status.Ahead, err = strconv.Atoi(fields[0]); err != nil {
		return WorktreeStatus{}, err
	}
	if status.Behind, err = strconv.Atoi(fields[1]); err != nil {
		return WorktreeStatus{}, err
	}
	return status, nil
}

// The errors of AddWorktreeContext about its start point, each returned
// wrapped with the branch before git worktree add runs.
var (
	// ErrExistingBranch is a start point given for a branch that exists,
	// in the repository or on origin: the worktree would check out the
	// branch where it is, so the start point could not be honoured.
	ErrExistingBranch = errors.New("the branch exists already, so a start point cannot be its start")
	// ErrNoStartPoint is no start point for a branch that exists neither
	// in the repository nor on origin: there is nothing to make it at.
	ErrNoStartPoint = errors.New("the branch is neither in the repository nor on origin, and a new branch needs a start point")
)

// AddWorktreeContext is AddWorktree under a context with bounded output,
// and stricter about the start point. It refuses a branch or start point
// that begins with '-' before running any git, and checks a start point
// with rev-parse before git worktree add, so a start point that names no
// commit leaves no directory behind. It checks out a branch that exists
// locally (refs/heads/<branch>), tracks one that exists on origin from
// exactly refs/remotes/origin/<branch>, so that a tag or another ref
// named origin/<branch> is never taken for it, and otherwise creates the
// branch at from. A from given for a branch that exists, locally or on
// origin, is ErrExistingBranch, and no from for one that exists in
// neither is ErrNoStartPoint: AddWorktree's guesses (ignoring from, or
// trying origin/<branch> as a revision) are refused instead.
//
// A call that returns an error leaves no worktree behind that it made. git
// is killed when ctx ends, which can be in the middle of the checkout or
// while a post-checkout hook runs, after the worktree was registered and
// the branch made; git's own clean-up does not run then. So the worktree
// is added locked, with a reason that holds a token of this call alone,
// and unlocked once the add succeeded; after a failure the registration
// whose lock holds the token, the directory whose .git names that
// registration (or an empty one) and a branch the add made, while it still
// points where it was made, are taken back (rollbackAdd). What the token
// does not name was not made by this call and is left alone.
func AddWorktreeContext(ctx context.Context, root, project, branch, from string) (Result, error) {
	if err := validateName(project, "project"); err != nil {
		return Result{}, err
	}
	if err := refuseOption("branch", branch); err != nil {
		return Result{}, err
	}
	if err := refuseOption("start point", from); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(branch) == "" {
		return Result{}, errors.New("branch name must not be empty")
	}
	projectPath := filepath.Join(root, project)
	barePath := filepath.Join(projectPath, bareDirName)
	if !exists(barePath) {
		return Result{}, fmt.Errorf("bare repository not found: %s", barePath)
	}
	if _, err := gitSmall(ctx, projectPath, nil, "check-ref-format", "--branch", branch); err != nil {
		if ctx.Err() != nil {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("invalid branch name %q", branch)
	}
	worktreeName := WorktreeName(branch)
	worktreePath := filepath.Join(projectPath, worktreeName)
	if exists(worktreePath) {
		return Result{}, fmt.Errorf("%s already exists", worktreePath)
	}
	bare := func(args ...string) []string { return append([]string{"--git-dir", barePath}, args...) }
	refExists := func(ref string) (bool, error) {
		_, err := gitSmall(ctx, projectPath, nil, bare("show-ref", "--verify", "--quiet", ref)...)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return err == nil, nil
	}
	commitOf := func(rev string) (string, error) {
		out, err := gitSmall(ctx, projectPath, nil, bare("rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")...)
		return strings.TrimSpace(out), err
	}
	var fromCommit string
	if from != "" {
		var err error
		if fromCommit, err = commitOf(from); err != nil {
			if ctx.Err() != nil {
				return Result{}, err
			}
			return Result{}, fmt.Errorf("start point %q is not a commit", from)
		}
	}
	local, err := refExists("refs/heads/" + branch)
	if err != nil {
		return Result{}, err
	}
	remote, err := refExists("refs/remotes/origin/" + branch)
	if err != nil {
		return Result{}, err
	}
	token, err := addToken()
	if err != nil {
		return Result{}, err
	}
	// start is the commit a branch the add makes points to, resolved before
	// the add; "" where the add makes no branch or the commit is not known
	var start string
	args := []string{"worktree", "add", "--lock", "--reason", token}
	switch {
	case (local || remote) && from != "":
		return Result{}, fmt.Errorf("%w: %s", ErrExistingBranch, branch)
	case local:
		args = append(args, "--end-of-options", worktreePath, branch)
	case remote:
		args = append(args, "-b", branch, "--end-of-options", worktreePath, "refs/remotes/origin/"+branch)
		if start, err = commitOf("refs/remotes/origin/" + branch); err != nil {
			return Result{}, err
		}
	case from != "":
		args = append(args, "-b", branch, "--end-of-options", worktreePath, from)
		start = fromCommit
	default:
		return Result{}, fmt.Errorf("%w: %s", ErrNoStartPoint, branch)
	}
	if _, err := gitSmall(ctx, projectPath, nil, bare(args...)...); err != nil {
		rollbackAdd(ctx, barePath, worktreePath, token, branch, start)
		return Result{}, err
	}
	if _, err := gitSmall(ctx, projectPath, nil, bare("worktree", "unlock", "--end-of-options", worktreePath)...); err != nil {
		rollbackAdd(ctx, barePath, worktreePath, token, branch, start)
		return Result{}, err
	}
	return Result{Project: project, Worktree: worktreeName, ProjectPath: projectPath, BarePath: barePath, WorktreePath: worktreePath}, nil
}

// addToken is the lock reason of one AddWorktreeContext: words that say
// what holds the lock, should it ever be left behind, and 16 random bytes
// that no other call's token shares.
func addToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "devtools is adding this worktree (" + hex.EncodeToString(b[:]) + ")", nil
}

// adminFileBytes bounds the read of a file git keeps for a worktree, its
// lock reason or its .git file: 4 KiB, more than a path and a token.
const adminFileBytes = 4 << 10

// readSmall is at most adminFileBytes of the file at path, without its
// trailing line end; a longer file is an error. The file is opened without
// blocking, and one that is not regular is an error, so that a FIFO in its
// place cannot stall the caller.
func readSmall(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return "", err
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, adminFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > adminFileBytes {
		return "", fmt.Errorf("%s is longer than %d bytes", path, adminFileBytes)
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// rollbackAdd takes back what a failed git worktree add with the lock
// reason token made. git writes the lock into the worktree's registration
// (<bare>/worktrees/<name>) before it makes the directory, and makes the
// branch before either, so a registration whose lock holds token is this
// call's, and its existence says the add got past the branch:
//
//   - the directory at worktreePath is removed with all it holds when its
//     .git names that registration, and otherwise only when it is empty;
//   - the registration is removed;
//   - the branch, when the add was to make it (start is not ""), is
//     deleted only while it still points at start (git update-ref -d with
//     the old value), so a branch someone moved since is kept.
//
// Without such a registration git either never got that far or cleaned up
// after itself, and nothing is touched. The deletion of the branch runs
// git under ctx's values but not its end, within rollbackTimeout, since
// ctx has usually ended. Failures are not reported: the call already
// fails with the add's error, and what is left is what git left.
func rollbackAdd(ctx context.Context, barePath, worktreePath, token, branch, start string) {
	entries, err := os.ReadDir(filepath.Join(barePath, "worktrees"))
	if err != nil {
		return
	}
	admin := ""
	for _, e := range entries {
		dir := filepath.Join(barePath, "worktrees", e.Name())
		if reason, err := readSmall(filepath.Join(dir, "locked")); err == nil && reason == token {
			admin = dir
			break
		}
	}
	if admin == "" {
		return
	}
	if dotGit, err := readSmall(filepath.Join(worktreePath, ".git")); err == nil {
		named, ok := strings.CutPrefix(dotGit, "gitdir: ")
		if ok && !filepath.IsAbs(named) {
			named = filepath.Join(worktreePath, named)
		}
		if ok && canonicalPath(named) == canonicalPath(admin) {
			_ = os.RemoveAll(worktreePath)
		}
	} else {
		// only an empty directory goes: os.Remove refuses any other
		_ = os.Remove(worktreePath)
	}
	_ = os.RemoveAll(admin)
	if start == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	_, _ = gitSmall(rctx, filepath.Dir(barePath), nil, "--git-dir", barePath, "update-ref", "-d", "refs/heads/"+branch, start)
}
