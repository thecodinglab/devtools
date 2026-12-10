package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The module builds on linux and on darwin (the flake's packages and checks
// are of both), and so must its tests, the test-only packages among them,
// internal/e2e included although only the dev shell runs it: a test file
// that names what only one system's syscall package has (syscall.Getsid is
// darwin's and not linux's) breaks every build of its package on the other
// system, even when the test that uses it is not selected. One machine
// cannot build for the other with cgo, so the test type-checks every
// package and its tests with go vet for both systems with cgo off: the
// files that use cgo are left out of that check, and the flake's checks
// build them on each system.

// typeCheckSystems are the systems every package and its tests must
// type-check for.
var typeCheckSystems = []string{"linux", "darwin"}

// vetFor runs go vet on the packages of patterns in dir for goos on arm64,
// with cgo off and the go environment of the test otherwise (in the sandbox the
// module proxy of the build), and returns its output and whether it
// succeeded.
func vetFor(t *testing.T, dir, goos string, patterns ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("go", append([]string{"vet"}, patterns...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH=arm64", "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatalf("go vet: %v", err)
	}
	return string(out), err == nil
}

func TestEveryPackageAndItsTestsTypeCheckOnLinuxAndDarwin(t *testing.T) {
	root := moduleRoot(t)
	for _, goos := range typeCheckSystems {
		if out, ok := vetFor(t, root, goos, "./..."); !ok {
			t.Errorf("go vet ./... for %s failed:\n%s", goos, out)
		}
	}
}

func TestTheTypeCheckCatchesATestFileOnlyDarwinBuilds(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":    "module fixture\n\ngo 1.22\n",
		"x.go":      "package fixture\n",
		"x_test.go": "package fixture\n\nimport (\n\t\"syscall\"\n\t\"testing\"\n)\n\nfunc TestX(t *testing.T) { syscall.Getsid(0) }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, ok := vetFor(t, dir, "darwin", "./..."); !ok {
		t.Fatalf("the fixture does not type-check for darwin:\n%s", out)
	}
	if out, ok := vetFor(t, dir, "linux", "./..."); ok || !strings.Contains(out, "undefined: syscall.Getsid") {
		t.Fatalf("go vet for linux passed a test file that calls syscall.Getsid:\n%s", out)
	}
}
