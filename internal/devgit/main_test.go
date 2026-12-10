package devgit

import (
	"os"
	"testing"

	"devtools/internal/testkit"
)

// TestMain keeps every git of these tests away from the developer's git
// configuration: a global commit.gpgsign would make RebaseCurrent ask a
// signing agent, which refuses a session without a terminal.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "devtools-devgit-test")
	if err != nil {
		panic(err)
	}
	if err := testkit.IsolateGit(tmp); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}
