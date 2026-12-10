package testkit

import (
	"os"
	"path/filepath"
	"strings"
)

// GitIdentity is the identity in the global git configuration IsolateGit
// leaves a test, so a commit needs nothing else; there is no signing.
const GitIdentity = "[user]\n\tname = Test\n\temail = test@example.com\n"

// IsolateGit keeps every git a test binary runs away from the developer's
// git configuration. It is meant for TestMain, before any test runs, and
// changes the environment of the whole process: it removes every GIT_
// variable (GIT_DIR, GIT_CONFIG_*, ...), writes GitIdentity to dir/gitconfig
// and makes that the global configuration, and turns the system
// configuration off. That configuration also points core.excludesFile and
// core.attributesFile at empty files in dir: git otherwise reads the
// developer's $XDG_CONFIG_HOME/git/ignore and attributes (or those under
// ~/.config) whatever the global configuration is. What a git of the test
// sees after it is that file, the repository's own configuration and
// whatever the test sets itself.
//
// Without it a global commit.gpgsign of the developer makes every commit
// git makes for the code under test (a rebase, a squash) ask a signing
// agent, which refuses a session without a terminal, and a global ignore
// file of the developer can make the git add of a test fail.
func IsolateGit(dir string) error {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			os.Unsetenv(name)
		}
	}
	ignore := filepath.Join(dir, "gitignore")
	attributes := filepath.Join(dir, "gitattributes")
	for _, empty := range []string{ignore, attributes} {
		if err := os.WriteFile(empty, nil, 0o644); err != nil {
			return err
		}
	}
	config := filepath.Join(dir, "gitconfig")
	content := GitIdentity + "[core]\n" +
		"\texcludesFile = " + gitConfigQuote(ignore) + "\n" +
		"\tattributesFile = " + gitConfigQuote(attributes) + "\n"
	if err := os.WriteFile(config, []byte(content), 0o644); err != nil {
		return err
	}
	os.Setenv("GIT_CONFIG_GLOBAL", config)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return nil
}

// gitConfigQuote quotes value for a git configuration file, so any path
// reads back as it is.
func gitConfigQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}
