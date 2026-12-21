package harness

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is a harness version: major.minor.patch and an optional
// pre-release after a dash ("0.175.0-alpha.2"), which sorts before the
// release it precedes. A missing patch is 0.
type Version struct {
	Major, Minor, Patch int
	Pre                 string
}

func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// versionPattern finds a version inside what a harness prints: "2.1.336
// (Claude Code)", "codex-cli 0.174.0", the user agent
// "p0probe/0.174.0 (Mac OS 27.2.1; arm64)".
var versionPattern = regexp.MustCompile(`(\d{1,9})\.(\d{1,9})(?:\.(\d{1,9}))?(?:-([0-9A-Za-z][0-9A-Za-z.-]{0,63}))?`)

// ParseVersion finds the first version in s.
func ParseVersion(s string) (Version, error) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return Version{}, fmt.Errorf("harness: no version in %q", s)
	}
	var v Version
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		v.Patch, _ = strconv.Atoi(m[3])
	}
	v.Pre = m[4]
	return v, nil
}

// Compare returns -1, 0 or +1 as v sorts before, with or after w. Numbers
// compare as numbers; a pre-release sorts before its release, and two
// pre-releases compare by their dot-separated parts, numeric parts as
// numbers and before others, as semantic versioning has it.
func (v Version) Compare(w Version) int {
	for _, d := range [][2]int{{v.Major, w.Major}, {v.Minor, w.Minor}, {v.Patch, w.Patch}} {
		if c := cmpInt(d[0], d[1]); c != 0 {
			return c
		}
	}
	switch {
	case v.Pre == w.Pre:
		return 0
	case v.Pre == "":
		return 1
	case w.Pre == "":
		return -1
	}
	a, b := strings.Split(v.Pre, "."), strings.Split(w.Pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		x, xerr := strconv.Atoi(a[i])
		y, yerr := strconv.Atoi(b[i])
		switch {
		case xerr == nil && yerr == nil:
			if c := cmpInt(x, y); c != 0 {
				return c
			}
		case xerr == nil:
			return -1
		case yerr == nil:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	return cmpInt(len(a), len(b))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// VersionError is the error of a harness older than a driver accepts. It
// is ErrTooOld (errors.Is), so that a caller that only needs to know the
// kind, or that got the error over the wire without its versions, words
// it the same way.
type VersionError struct {
	Harness Name
	Got     Version
	Min     Version
}

func (e *VersionError) Error() string {
	return fmt.Sprintf("harness: %s %s is older than %s, the oldest devtools ai supports", e.Harness, e.Got, e.Min)
}

// Is makes a VersionError ErrTooOld.
func (e *VersionError) Is(target error) bool { return target == ErrTooOld }

// ErrTooOld is the kind of a harness older than a driver accepts: every
// *VersionError is it.
var ErrTooOld = errors.New("harness: the harness is older than devtools ai supports")

// ErrNotInstalled is the kind of the error of a Spawner that found no
// program to start: internal/ai/proc wraps it, with exec.ErrNotFound, when
// the harness's binary is on no directory of PATH, so that the callers
// above the drivers, which may not import os/exec, tell a harness that is
// not installed from one that failed to start.
var ErrNotInstalled = errors.New("harness: the harness is not installed")

// CheckVersion parses the version a harness reported and holds it against
// the driver's bounds: below min it returns a *VersionError, so Probe
// refuses the harness; above tested, the newest version the driver was
// tested with, it reports provisional, which Probe shows as a notice of
// code NoticeProvisional. min and tested are versions as ParseVersion
// reads them and must parse.
func CheckVersion(h Name, reported, min, tested string) (v Version, provisional bool, err error) {
	v, err = ParseVersion(reported)
	if err != nil {
		return Version{}, false, err
	}
	lo, err := ParseVersion(min)
	if err != nil {
		return Version{}, false, err
	}
	hi, err := ParseVersion(tested)
	if err != nil {
		return Version{}, false, err
	}
	if v.Compare(lo) < 0 {
		return v, false, &VersionError{Harness: h, Got: v, Min: lo}
	}
	return v, v.Compare(hi) > 0, nil
}
