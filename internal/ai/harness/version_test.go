package harness

import (
	"errors"
	"testing"
)

func TestAVersionBelowTheMinimumIsRefusedAndANewerOneIsProvisional(t *testing.T) {
	const min, tested = "2.1.300", "2.1.336"
	for _, c := range []struct {
		reported    string
		refused     bool
		provisional bool
	}{
		{"2.1.336 (Claude Code)", false, false},
		{"2.1.300", false, false},
		{"2.1.299", true, false},
		{"1.9.999", true, false},
		{"2.1.337", false, true},
		{"2.2", false, true},
		{"3.0.0-alpha.1", false, true},
		{"2.1.300-rc.1", true, false}, // a pre-release sorts before its release
	} {
		v, prov, err := CheckVersion(Claude, c.reported, min, tested)
		var ve *VersionError
		if refused := errors.As(err, &ve); refused != c.refused {
			t.Errorf("%q: refused %v (%v), want %v", c.reported, refused, err, c.refused)
			continue
		}
		if c.refused {
			if ve.Got != v || ve.Min.String() != min || ve.Harness != Claude {
				t.Errorf("%q: the error says %+v", c.reported, ve)
			}
			continue
		}
		if prov != c.provisional {
			t.Errorf("%q: provisional %v, want %v", c.reported, prov, c.provisional)
		}
	}
	if _, _, err := CheckVersion(Codex, "codex-cli", "0.174.0", "0.174.0"); err == nil {
		t.Error("a text without a version was accepted")
	}
}

func TestVersionsAreFoundInWhatTheHarnessesPrint(t *testing.T) {
	for s, want := range map[string]string{
		"2.1.336 (Claude Code)": "2.1.336",
		"codex-cli 0.174.0":     "0.174.0",
		"p0probe/0.174.0 (Mac OS 27.2.1; arm64) xterm-256color (p0probe; 0)": "0.174.0",
		"v0.175.0-alpha.2": "0.175.0-alpha.2",
		"1.2":              "1.2.0",
	} {
		v, err := ParseVersion(s)
		if err != nil || v.String() != want {
			t.Errorf("ParseVersion(%q) = %v, %v; want %s", s, v, err, want)
		}
	}
}

func TestVersionsSortAsSemanticVersioningSays(t *testing.T) {
	order := []string{"0.9.0", "0.10.0", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1"}
	for i := range order {
		for j := range order {
			a, _ := ParseVersion(order[i])
			b, _ := ParseVersion(order[j])
			if got, want := a.Compare(b), cmpInt(i, j); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
}
