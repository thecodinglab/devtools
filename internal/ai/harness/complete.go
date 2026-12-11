package harness

import (
	"path/filepath"
	"strings"
)

// CompletionPath turns one path a harness offered for an @ mention into
// the form Session.Complete returns: relative to cwd, with / as the
// separator, and ending in / when dir is set. p is absolute, or relative
// to base, the directory the harness resolved it against (its own idea of
// the cwd, or a search root); "" for base is cwd. ok is false for a path
// that is empty, or that lies outside cwd or is cwd itself: an @ mention
// names something under the session's directory, and a path that climbs
// out of it (a file under the harness's config directory, a root the
// harness had from elsewhere) is not offered. Only the strings are
// compared; nothing on disk is read, so a symlink is taken as it is
// spelled. With cwd "" only a path that is relative to base, base "" as
// well, and stays below it is kept.
func CompletionPath(cwd, base, p string, dir bool) (string, bool) {
	if p == "" {
		return "", false
	}
	if base == "" {
		base = cwd
	}
	if !filepath.IsAbs(p) {
		if base == "" {
			return local(filepath.Clean(p), dir)
		}
		p = filepath.Join(base, p)
	}
	if cwd == "" {
		return "", false
	}
	rel, err := filepath.Rel(cwd, p)
	if err != nil {
		return "", false
	}
	return local(rel, dir)
}

// local returns rel with / separators, and a trailing / for a directory,
// when it stays below the directory it is relative to.
func local(rel string, dir bool) (string, bool) {
	if !filepath.IsLocal(rel) || rel == "." {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if dir && !strings.HasSuffix(rel, "/") {
		rel += "/"
	}
	return rel, true
}
