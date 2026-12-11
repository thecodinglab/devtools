package index

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"devtools/internal/devgit"
	"devtools/internal/discovery"
)

// ScopeKind is one of the four search scopes of section 5 of the plan
// ("Search scopes"), as the hub's scope bar has them, or the machines
// scope of the picker.
type ScopeKind string

const (
	// ScopeDefault is no kind: ResolveScope chooses worktree inside a
	// worktree and directory, at the caller's cwd, elsewhere.
	ScopeDefault   ScopeKind = ""
	ScopeWorktree  ScopeKind = "worktree"
	ScopeProject   ScopeKind = "project"
	ScopeDirectory ScopeKind = "directory"
	ScopeAll       ScopeKind = "all"
	// ScopeMachines is all of this machine and of every machine of the
	// config's machine lines (section 2, "Machines"). The other machines
	// are the caller's to ask (internal/ai/peers): another machine
	// searches every directory of its own, so this one's part of the
	// search is the all scope, and ResolveScope resolves it as all.
	ScopeMachines ScopeKind = "machines"
)

// Scope is the scope a query asks for. Dir is the directory of the
// directory kind ("" is the caller's cwd); the other kinds take nothing
// from it.
type Scope struct {
	Kind ScopeKind
	Dir  string
}

// ErrNoProject is the error of a worktree or project scope asked for
// outside every project of the workspace roots.
var ErrNoProject = errors.New("index: not inside a project of the workspace roots")

// Resolved is a scope made concrete for one cwd.
type Resolved struct {
	// Kind is the kind asked for, or the default one chosen.
	Kind ScopeKind
	// Prefixes are the directories a conversation's cwd must be inside,
	// each in the spelling pathKey gives; nil for the all scope, which
	// matches every cwd. A cwd matches a prefix by whole path
	// components: /a/b holds /a/b and /a/b/c, not /a/bc.
	Prefixes []string
	// Exact are the spellings Codex's thread/list is asked with for the
	// worktree and directory scopes, one call each: the directory as
	// pathKey resolves it, and as the caller wrote it (a directory) or
	// under the workspace root as the config spells it (a worktree).
	// Codex compares a cwd that no longer exists only as written, and
	// returns each thread with the spelling it was started with, so a
	// deleted worktree is found only under both. nil for the wider
	// scopes.
	Exact []string
}

// ResolveScope makes the scope of kind concrete for a caller in cwd, an
// absolute path, under the workspace roots (absolute; a relative root is
// passed over, as no project lies under it):
//
//   - worktree: the worktree that holds cwd (locate): of a bare-layout
//     project as the cli finds it, or a plain repository of a root as the
//     hub lists it;
//   - project: every worktree of that project, found through
//     discovery.Scan of its root as the hub finds them, or the project's
//     directory when the scan lists none;
//   - directory: dir, made absolute against cwd, or cwd itself when dir is
//     "";
//   - all: no prefix at all;
//   - machines: this machine's part of a search across machines, which
//     is all, and is resolved with the kind all.
//
// ScopeDefault is worktree when cwd is inside a worktree and directory
// (at dir, else cwd) otherwise. A worktree or project scope outside every
// project is ErrNoProject; an unknown kind is an error.
func ResolveScope(roots []string, cwd string, kind ScopeKind, dir string) (Resolved, error) {
	if !filepath.IsAbs(cwd) {
		return Resolved{}, fmt.Errorf("index: the cwd %q is not an absolute path", cwd)
	}
	cwd = filepath.Clean(cwd)
	switch kind {
	case ScopeDefault:
		if p, ok := locate(roots, cwd); ok && p.worktree != "" && dir == "" {
			return p.scope(), nil
		}
		return ResolveScope(roots, cwd, ScopeDirectory, dir)
	case ScopeWorktree:
		p, ok := locate(roots, cwd)
		if !ok || p.worktree == "" {
			return Resolved{}, fmt.Errorf("%w: %s has no worktree", ErrNoProject, cwd)
		}
		return p.scope(), nil
	case ScopeProject:
		p, ok := locate(roots, cwd)
		if !ok {
			return Resolved{}, fmt.Errorf("%w: %s", ErrNoProject, cwd)
		}
		return Resolved{Kind: ScopeProject, Prefixes: projectWorktrees(p.root, p.project)}, nil
	case ScopeDirectory:
		if dir == "" {
			dir = cwd
		} else if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		return exactScope(ScopeDirectory, pathKey(filepath.Clean(dir)), filepath.Clean(dir)), nil
	case ScopeAll, ScopeMachines:
		return Resolved{Kind: ScopeAll}, nil
	}
	return Resolved{}, fmt.Errorf("index: no scope %q: use worktree, project, directory, all or machines", kind)
}

// exactScope is the scope of one directory, key in pathKey's spelling,
// matched by prefix and asked of Codex by key and by each other spelling
// of it.
func exactScope(kind ScopeKind, key string, spellings ...string) Resolved {
	r := Resolved{Kind: kind, Prefixes: []string{key}, Exact: []string{key}}
	for _, s := range spellings {
		if !slices.Contains(r.Exact, s) {
			r.Exact = append(r.Exact, s)
		}
	}
	return r
}

// place is where a cwd lies among the projects of the workspace roots.
type place struct {
	// root is the workspace root, as the config has it.
	root    string
	project string
	// worktree is the name of the worktree that holds the cwd, "" for a
	// cwd in a project's own directory, outside its worktrees.
	worktree string
	// key is the worktree's directory in pathKey's spelling, and literal
	// the same under root as the config spells it: a worktree deleted
	// since, whose threads Codex matches only as they were written, is
	// asked for by both.
	key, literal string
}

// scope is the worktree scope of the place.
func (p place) scope() Resolved {
	return exactScope(ScopeWorktree, p.key, p.literal)
}

// locate finds the project, and the worktree, that hold cwd under the
// first root that has one:
//
//   - a bare-layout project, as the cli finds it (devgit.InferProject
//     and devgit.InferProjectWorktree): <root>/<project>/<worktree>;
//   - else a plain repository the hub lists (discovery.RepoAt):
//     <root>/<project>, a project of the one worktree "main" that is the
//     repository's own directory.
//
// cwd is taken in pathKey's spelling, so that a cwd deleted since, written
// through a symlink of the root, is still found in its project.
func locate(roots []string, cwd string) (place, bool) {
	key := pathKey(cwd)
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		root = filepath.Clean(root)
		if project, err := devgit.InferProject(root, key); err == nil {
			p := place{root: root, project: project}
			if _, wt, err := devgit.InferProjectWorktree(root, key); err == nil {
				p.worktree = wt
				p.key = filepath.Join(pathKey(root), project, wt)
				p.literal = filepath.Join(root, project, wt)
			}
			return p, true
		}
		rootKey := pathKey(root)
		rel, ok := strings.CutPrefix(key, rootKey+string(filepath.Separator))
		if !ok || rel == "" {
			continue
		}
		first, _, _ := strings.Cut(rel, string(filepath.Separator))
		if t, ok := discovery.RepoAt(rootKey, first); ok {
			return place{
				root: root, project: t.Project, worktree: t.Worktree,
				key: filepath.Join(rootKey, first), literal: filepath.Join(root, first),
			}, true
		}
	}
	return place{}, false
}

// projectWorktrees returns the worktree directories of the project under
// root, each in pathKey's spelling: the ones discovery.Scan lists, as the
// hub lists them, or the project's directory when the scan fails or lists
// none (every worktree of the bare layout lies inside it).
func projectWorktrees(root, project string) []string {
	var out []string
	targets, err := discovery.Scan(root)
	if err == nil {
		for _, t := range targets {
			if t.Project == project {
				out = append(out, pathKey(t.Path))
			}
		}
	}
	if len(out) == 0 {
		out = []string{pathKey(filepath.Join(root, project))}
	}
	return out
}

// maxPathDepth bounds the walk of pathKey up a path that does not exist.
const maxPathDepth = 256

// pathKey is the spelling cwds are compared by. A path that exists is
// Canonical: every symlink resolved. A path that no longer exists keeps
// the part that is gone as written, but the deepest directory above it
// that still exists is resolved: a deleted worktree recorded under
// /tmp/w and under /private/tmp/w is one directory, as it was while it
// existed. Canonical alone keeps the whole of a deleted path as written,
// which would split it. A relative path, which no harness records, is
// only cleaned and never matches an absolute prefix.
func pathKey(path string) string {
	if path == "" {
		return ""
	}
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(real)
	}
	if !filepath.IsAbs(path) {
		return path
	}
	var rest []string
	dir := path
	for range maxPathDepth {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		rest = append(rest, filepath.Base(dir))
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return filepath.Clean(real)
		}
		dir = parent
	}
	return path
}

// within reports whether path, in pathKey's spelling, is prefix or lies
// inside it, by whole path components.
func within(path, prefix string) bool {
	if path == prefix {
		return true
	}
	if strings.HasSuffix(prefix, string(filepath.Separator)) {
		return strings.HasPrefix(path, prefix)
	}
	return strings.HasPrefix(path, prefix+string(filepath.Separator))
}

// matches reports whether path, in pathKey's spelling, is inside the
// scope.
func (r Resolved) matches(path string) bool {
	if r.Prefixes == nil {
		return true
	}
	for _, p := range r.Prefixes {
		if within(path, p) {
			return true
		}
	}
	return false
}

// claudeNear tells the names of the directories under Claude's projects
// directory where the sessions of r are likely to be: those Claude gives
// to a cwd inside one of its prefixes, or of its spellings, by the name's
// prefix (ProjectName). nil for the all scope, whose sessions are
// everywhere. A session elsewhere, whose cwd changed after it started, is
// still in r; the search only lists it later.
func (r Resolved) claudeNear() func(project string) bool {
	if r.Prefixes == nil {
		return nil
	}
	var names []string
	for _, p := range slices.Concat(r.Prefixes, r.Exact) {
		if n := ProjectName(p); !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return func(project string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(project, n) })
	}
}

// worktreeLabel is "<project>/<worktree>" of the worktree that holds cwd
// under the roots (locate), "" outside every worktree.
func worktreeLabel(roots []string, cwd string) string {
	p, ok := locate(roots, cwd)
	if !ok || p.worktree == "" {
		return ""
	}
	return p.project + "/" + p.worktree
}
