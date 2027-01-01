package devgit

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"devtools/internal/testkit"
)

// TestMain keeps every git of these tests away from the developer's git
// configuration: a global commit.gpgsign would make RebaseCurrent ask a
// signing agent, which refuses a session without a terminal. It first
// lets the test binary run as the helper programs of these tests.
func TestMain(m *testing.M) {
	testkit.RegisterHelper(movingGitHelper, helperMovingGit)
	testkit.RegisterHelper(mergeKilledHelper, helperMergeKilled)
	testkit.RunHelper()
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

// The variables of the moving git: the real git it runs, and the move it
// makes, "<repository>\n<ref>\n<commit>".
const (
	movingGitHelper = "movinggit"
	realGitVar      = "DEVTOOLS_TEST_REAL_GIT"
	moveVar         = "DEVTOOLS_TEST_MOVE"
)

// helperMovingGit is a git that moves a ref under its caller: run as git,
// first on PATH, it sets the ref of moveVar to its commit when it is asked
// for a --stat, and then becomes the real git with the same arguments, so
// a caller that runs git several times sees the ref move between two of
// them.
func helperMovingGit(args []string) int {
	real := os.Getenv(realGitVar)
	if slices.Contains(args, "--stat") {
		move := strings.Split(os.Getenv(moveVar), "\n")
		if len(move) == 3 {
			if err := exec.Command(real, "-C", move[0], "update-ref", move[1], move[2]).Run(); err != nil {
				os.Stderr.WriteString("moving git: " + err.Error() + "\n")
				return 1
			}
		}
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, testkit.HelperVar+"=") {
			env = append(env, kv)
		}
	}
	err := syscall.Exec(real, append([]string{"git"}, args...), env)
	os.Stderr.WriteString("moving git: " + err.Error() + "\n")
	return 1
}
