package discovery

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

type Target struct {
	Label    string
	Project  string
	Worktree string
	Path     string
	Kind     string
}

func Scan(root string) ([]Target, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var targets []Target
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		found, err := scanProject(root, entry.Name())
		if err != nil {
			return nil, err
		}
		targets = append(targets, found...)
	}
	sortTargets(targets)
	return targets, nil
}

// ScanProject returns the targets Scan lists for the one project
// <root>/<project>, in Scan's order, looking at that directory alone: a
// directory beside it that cannot be read, which makes Scan fail, does
// not concern it. A project that is not a real directory (a symbolic link,
// which Scan does not enter either) or that does not exist has none.
func ScanProject(root, project string) ([]Target, error) {
	if info, err := os.Lstat(filepath.Join(root, project)); err != nil || !info.IsDir() {
		return nil, nil
	}
	targets, err := scanProject(root, project)
	if err != nil {
		return nil, err
	}
	sortTargets(targets)
	return targets, nil
}

// scanProject lists the targets of the directory <root>/<project>: the
// worktrees beside its .bare, or the directory itself as a plain
// repository.
func scanProject(root, project string) ([]Target, error) {
	projectPath := filepath.Join(root, project)
	barePath := filepath.Join(projectPath, ".bare")
	if isGitDir(barePath) {
		worktrees, err := os.ReadDir(projectPath)
		if err != nil {
			return nil, err
		}
		var targets []Target
		for _, wt := range worktrees {
			if !wt.IsDir() || wt.Name() == ".bare" {
				continue
			}
			wtPath := filepath.Join(projectPath, wt.Name())
			if isWorktree(wtPath) {
				targets = append(targets, Target{
					Label:    project + "/" + wt.Name(),
					Project:  project,
					Worktree: wt.Name(),
					Path:     wtPath,
					Kind:     "worktree",
				})
			}
		}
		return targets, nil
	}
	if t, ok := RepoAt(root, project); ok {
		return []Target{t}, nil
	}
	return nil, nil
}

// sortTargets sorts targets by label, as Scan lists them.
func sortTargets(targets []Target) {
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].Label < targets[j].Label
	})
}

// RepoAt returns the target Scan lists for <root>/<project> when it is a
// plain repository, of Kind "repo": a real directory (not a symlink, as
// Scan enters none) that is not a bare-layout project and holds a Git
// checkout. It looks at that one directory only, where Scan reads the
// whole root.
func RepoAt(root, project string) (Target, bool) {
	projectPath := filepath.Join(root, project)
	if stat, err := os.Lstat(projectPath); err != nil || !stat.IsDir() {
		return Target{}, false
	}
	if isGitDir(filepath.Join(projectPath, ".bare")) || !isWorktree(projectPath) {
		return Target{}, false
	}
	return Target{Label: project, Project: project, Worktree: "main", Path: projectPath, Kind: "repo"}, true
}

func Resolve(targets []Target, query string) (Target, error) {
	matches, err := ResolveMatches(targets, query)
	if err != nil {
		return Target{}, err
	}
	if len(matches) > 1 {
		labels := make([]string, len(matches))
		for i, match := range matches {
			labels[i] = match.Label
		}
		return Target{}, fmt.Errorf("ambiguous target %q: %s", query, strings.Join(labels, ", "))
	}
	return matches[0], nil
}

func ResolveMatches(targets []Target, query string) ([]Target, error) {
	if query == "" {
		return nil, errors.New("empty target")
	}
	if abs, err := filepath.Abs(query); err == nil && isWorktree(abs) {
		base := filepath.Base(abs)
		parent := filepath.Base(filepath.Dir(abs))
		return []Target{{Label: parent + "/" + base, Project: parent, Worktree: base, Path: abs, Kind: "path"}}, nil
	}
	var matches []Target
	for _, target := range targets {
		if target.Label == query || target.Path == query || strings.Contains(target.Label, query) {
			matches = append(matches, target)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no target matches %q", query)
	}
	return matches, nil
}

func isGitDir(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || !stat.IsDir() {
		return false
	}
	return exists(filepath.Join(path, "HEAD")) && exists(filepath.Join(path, "objects"))
}

// maxGitFile bounds what isWorktree reads of a .git file: Git writes one
// line, "gitdir: <path>", and a path is at most a few KiB long. Only the
// start of the file is looked at, so a longer file is read no further.
const maxGitFile = 16 << 10

// isWorktree reports whether path holds a Git checkout: a .git directory
// with a HEAD, or a .git file that begins with a gitdir line. The .git of
// a directory under a workspace root is foreign, so a .git file is opened
// non-blocking and read only if the opened file is regular (a fifo there
// would block the open, and so the hub's scan, forever), and at most
// maxGitFile bytes of it are read.
func isWorktree(path string) bool {
	gitPath := filepath.Join(path, ".git")
	stat, err := os.Stat(gitPath)
	if err != nil {
		return false
	}
	if stat.IsDir() {
		return exists(filepath.Join(gitPath, "HEAD"))
	}
	f, err := os.OpenFile(gitPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitFile))
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(data)), "gitdir:")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
