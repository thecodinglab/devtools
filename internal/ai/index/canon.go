package index

import "path/filepath"

// Canonical returns the spelling of path that conversations are compared
// by (section 5 of the plan, "Paths"): every symlink resolved with
// filepath.EvalSymlinks, then cleaned. macOS reports /tmp as /private/tmp
// and t.TempDir as /private/var/..., and a harness stores whichever
// spelling it was started with, so two spellings of one directory must
// become one before they are compared.
//
// A path that cannot be resolved, because it or a directory on the way no
// longer exists or cannot be searched, stays as written, only cleaned: a
// deleted worktree is still found under the spelling its conversations
// recorded. Canonical touches no file other than through EvalSymlinks and
// never fails.
func Canonical(path string) string {
	if path == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(path)
}
