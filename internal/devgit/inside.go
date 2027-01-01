package devgit

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// What lies in a worktree that git itself would pass over without a word.

// pathBytes is the longest record of a listing of files that is read: 64
// KiB, far beyond any path.
const pathBytes = 64 << 10

// recordWriter hands each record of a listing, which ends with a NUL, to
// each, and keeps no more than one.
type recordWriter struct {
	rest []byte
	each func(record string)
}

func (w *recordWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, 0)
		if i < 0 {
			break
		}
		w.each(string(append(w.rest, p[:i]...)))
		w.rest, p = w.rest[:0], p[i+1:]
	}
	if len(w.rest)+len(p) > pathBytes {
		return 0, io.ErrShortBuffer
	}
	w.rest = append(w.rest, p...)
	return n, nil
}

// ignoredInTheWay names a file git does not know in the checkout at dir that
// going from the commit from to the commit to would write over, "" without
// one. git refuses that for an untracked file but not for an ignored one,
// and git reset has no option for it.
func ignoredInTheWay(ctx context.Context, dir, from, to string) (string, error) {
	var there []string
	names := onDisk{}
	in := &recordWriter{each: func(path string) {
		if at := firstThere(dir, path); at != "" {
			there = append(there, names.spelling(dir, at))
		}
	}}
	err := runGit(ctx, dir, nil, func(func()) io.Writer { return in },
		"diff", "--name-only", "-z", "--no-renames", "--diff-filter=A", "--no-ext-diff", from, to, "--")
	if err != nil {
		return "", err
	}
	// what is there may be a tracked file that makes room
	for len(there) > 0 {
		n := min(len(there), 200)
		var found string
		out := &recordWriter{each: func(path string) {
			if found == "" {
				found = path
			}
		}}
		args := append([]string{"--literal-pathspecs", "ls-files", "--others", "-z", "--"}, there[:n]...)
		if err := runGit(ctx, dir, nil, func(func()) io.Writer { return out }, args...); err != nil {
			return "", err
		}
		if found != "" {
			return found, nil
		}
		there = there[n:]
	}
	return "", nil
}

// firstThere is what is in the place of the new file path in dir: something
// of its name, or a file where it needs a directory; "" when nothing is.
func firstThere(dir, path string) string {
	for i := 0; i <= len(path); i++ {
		if i < len(path) && path[i] != '/' {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, path[:i]))
		if err != nil {
			return ""
		}
		if i == len(path) || !info.IsDir() {
			return path[:i]
		}
	}
	return ""
}

// onDisk finds how names are spelled on a disk that takes several spellings
// for one, by case or by how an accent is written: git compares a path it is
// asked for by its bytes. It keeps the directories it has read.
type onDisk map[string][]os.DirEntry

// spelling is path, which exists in dir, as the disk has it.
func (d onDisk) spelling(dir, path string) string {
	var out string
	for _, name := range strings.Split(path, "/") {
		out = filepath.Join(out, d.name(filepath.Join(dir, out), name))
	}
	return out
}

// name is the entry of dir that name stands for, name when none is found.
func (d onDisk) name(dir, name string) string {
	entries, ok := d[dir]
	if !ok {
		entries, _ = os.ReadDir(dir)
		d[dir] = entries
	}
	for _, e := range entries {
		if e.Name() == name {
			return name
		}
	}
	want, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return name
	}
	found := name
	for _, e := range entries {
		if info, err := e.Info(); err == nil && os.SameFile(info, want) {
			found = e.Name()
			if strings.EqualFold(found, name) {
				break // not another hard link of the file
			}
		}
	}
	return found
}

// holdsSubmodule says whether a submodule is checked out in the worktree at
// path, or was: git worktree remove asks the same, as the repository of a
// submodule lies in the git directory of the worktree and goes with it.
func holdsSubmodule(ctx context.Context, path, gitDir string) (bool, error) {
	if info, err := os.Stat(filepath.Join(gitDir, "modules")); err == nil && info.IsDir() {
		return true, nil
	}
	holds := false
	w := &recordWriter{each: func(entry string) { // <mode> <object> <stage> TAB <path>
		if _, name, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(entry, "160000 ") {
			if _, err := os.Lstat(filepath.Join(path, name, ".git")); err == nil {
				holds = true
			}
		}
	}}
	err := runGit(ctx, path, nil, func(func()) io.Writer { return w }, "ls-files", "--stage", "-z")
	return holds, err
}
