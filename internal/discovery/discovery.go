package discovery

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// Projects lists the names of the directories in root that Scan looks at
// as projects, in name order: every real directory, not a symbolic link.
// A root that does not exist has none.
func Projects(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// ProjectWorktrees returns every worktree of the project <root>/<project>:
// what ScanProject finds inside the project's directory, and also each
// linked worktree git records for the project's repository (in
// <.bare or .git>/worktrees/<name>/gitdir) that lies elsewhere and still
// exists. Only those small files are read; no git runs.
//
// A worktree found elsewhere is of Kind "worktree" and named after its
// directory, or after git's name for it when another worktree of the
// project has that name already. A plain repository that has linked
// worktrees elsewhere is listed as a worktree too, named "main" as RepoAt
// names it, so that the hub groups it with them. Only a worktree whose
// Path is <root>/<project>/<Worktree>, beside a .bare, is one devtools
// manages: merging or removing one by name works on that path alone.
func ProjectWorktrees(root, project string) ([]Target, error) {
	projectPath := filepath.Join(root, project)
	if info, err := os.Lstat(projectPath); err != nil || !info.IsDir() {
		return nil, nil
	}
	targets, err := scanProject(root, project)
	if err != nil {
		return nil, err
	}
	gitDir := filepath.Join(projectPath, ".bare")
	if !isGitDir(gitDir) {
		if len(targets) == 0 {
			return nil, nil
		}
		// a plain repository; when its .git is a file, the checkout is
		// itself a worktree of another repository, whose worktrees these
		// are not
		gitDir = filepath.Join(projectPath, ".git")
	}
	extra := linkedWorktrees(gitDir, targets)
	names := map[string]bool{}
	for i := range targets {
		if len(extra) > 0 && targets[i].Kind == "repo" {
			targets[i].Kind = "worktree"
			targets[i].Label = project + "/" + targets[i].Worktree
		}
		names[targets[i].Worktree] = true
	}
	for _, l := range extra {
		name := filepath.Base(l.path)
		if names[name] {
			name = l.name
		}
		for n, base := 2, name; names[name]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		names[name] = true
		targets = append(targets, Target{
			Label:    project + "/" + name,
			Project:  project,
			Worktree: name,
			Path:     l.path,
			Kind:     "worktree",
		})
	}
	sortTargets(targets)
	return targets, nil
}

// linked is a worktree git records in a repository: its name in
// <gitdir>/worktrees and its directory.
type linked struct {
	name, path string
}

// linkedWorktrees returns the linked worktrees recorded in gitDir whose
// directory still holds a checkout and is none of known, in the order of
// git's names for them. It reads <gitDir>/worktrees/<name>/gitdir, which
// holds the path of the worktree's .git file: absolute, or relative to
// that directory when git writes relative paths
// (worktree.useRelativePaths). A worktree whose directory is gone, which
// git would prune, is left out, and so is one inside gitDir itself.
func linkedWorktrees(gitDir string, known []Target) []linked {
	admin := filepath.Join(gitDir, "worktrees")
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(admin)
	if err != nil {
		return nil
	}
	have := map[string]bool{}
	for _, t := range known {
		have[filepath.Clean(t.Path)] = true
	}
	var seen []os.FileInfo // known and kept, once a match is not by spelling
	statted := false
	var out []linked
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(admin, entry.Name())
		data, ok := readSmall(filepath.Join(dir, "gitdir"))
		if !ok {
			continue
		}
		dotGit := strings.TrimSpace(data)
		if dotGit == "" || strings.ContainsAny(dotGit, "\n\x00") {
			continue
		}
		if !filepath.IsAbs(dotGit) {
			dotGit = filepath.Join(dir, dotGit)
		}
		path := filepath.Dir(filepath.Clean(dotGit))
		// one inside the git directory is a tool's own and nobody works
		// there: devtools merge prepares its commits in one (internal/devgit)
		if have[path] || insideOf(path, gitDir) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || !pointsBack(path, dir) {
			continue
		}
		// the same directory spelt another way, through a symbolic link
		if !statted {
			statted = true
			for _, t := range known {
				if ki, err := os.Stat(t.Path); err == nil {
					seen = append(seen, ki)
				}
			}
		}
		if slices.ContainsFunc(seen, func(fi os.FileInfo) bool { return os.SameFile(fi, info) }) {
			continue
		}
		have[path] = true
		seen = append(seen, info)
		out = append(out, linked{name: entry.Name(), path: path})
	}
	return out
}

// insideOf reports whether path lies below dir once the symbolic links of
// both are resolved, as git writes the one and the user the other.
func insideOf(path, dir string) bool {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	d, err := filepath.EvalSymlinks(dir)
	return err == nil && strings.HasPrefix(p, d+string(filepath.Separator))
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
	data, ok := readSmall(gitPath)
	return ok && strings.HasPrefix(strings.TrimSpace(data), "gitdir:")
}

// readSmall returns the first maxGitFile bytes of the regular file at
// path. The file is foreign, so it is opened non-blocking and read only if
// what was opened is a regular file: a fifo would block the open, and so
// the hub's scan, forever.
func readSmall(path string) (string, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitFile))
	if err != nil {
		return "", false
	}
	return string(data), true
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// pointsBack reports whether the directory path is the linked worktree
// whose record is the directory admin: its .git file names admin (as an
// absolute path or one relative to path). A record git has not pruned yet
// can name a directory that now holds another checkout, which is not this
// project's.
func pointsBack(path, admin string) bool {
	data, ok := readSmall(filepath.Join(path, ".git"))
	if !ok {
		return false
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(data), "gitdir:")
	if !ok {
		return false
	}
	target = strings.TrimSpace(target)
	if target == "" || strings.ContainsAny(target, "\n\x00") {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(path, target)
	}
	if filepath.Clean(target) == filepath.Clean(admin) {
		return true
	}
	ti, err := os.Stat(target)
	if err != nil {
		return false
	}
	ai, err := os.Stat(admin)
	return err == nil && os.SameFile(ti, ai)
}
