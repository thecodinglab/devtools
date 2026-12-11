package graphics

import "testing"

func TestOnlyKittyFrom028AndGhosttyFrom10DrawPlaceholders(t *testing.T) {
	for version, want := range map[string]bool{
		"kitty(0.35.2)":              true,
		"kitty(0.28.0)":              true,
		"kitty(1.0.0)":               true,
		"kitty(0.27.1)":              false,
		"kitty(0.35.2":               false,
		"kitty()":                    false,
		"kitty(x.y)":                 false,
		"ghostty 1.1.3":              true,
		"ghostty 1.0.0":              true,
		"ghostty 1.3.0-main+4f1c2a9": true,
		"ghostty 0.9.9":              false,
		"ghostty":                    false,
		"libghostty":                 false,
		"WezTerm 20240203-110809":    false,
		"Konsole 24.02.1":            false,
		"":                           false,
	} {
		if got := DrawsPlaceholders(version); got != want {
			t.Errorf("DrawsPlaceholders(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestVersionAtLeastReadsMajorAndMinor(t *testing.T) {
	for _, c := range []struct {
		v            string
		major, minor int
		want         bool
	}{
		{"0.28", 0, 28, true},
		{"0.28.1", 0, 28, true},
		{"0.9", 0, 28, false},
		{"1.0", 0, 28, true},
		{"10.0", 9, 99, true},
		{"1", 1, 0, false},
		{"1.", 1, 0, false},
		{".1", 0, 0, false},
		{"a.b", 0, 0, false},
		{"1.2-rc1", 1, 2, true},
		{"9999999999.0", 1, 0, false}, // more than nine digits: not a version
	} {
		if got := versionAtLeast(c.v, c.major, c.minor); got != c.want {
			t.Errorf("versionAtLeast(%q, %d, %d) = %v, want %v", c.v, c.major, c.minor, got, c.want)
		}
	}
}

func TestDevtoolsCountsAsDrawingPlaceholdersOnlyWithPaneGraphics(t *testing.T) {
	for version, want := range map[string]bool{
		"devtools 0.9.0 mac":                    true,
		"devtools 1.2.3+dirty build-host.local": true,
		"devtools unknown unknown":              true,
		"devtools 0.9.0":                        false,
		"devtools 0.9.0 mac extra":              false,
		"devtools  mac":                         false,
		"devtools":                              false,
		"devtools ":                             false,
		"libghostty":                            false,
		"tmux 3.4":                              false,
		"":                                      false,
		// The terminals that count anyway still count.
		"kitty(0.35.2)": true,
		"ghostty 1.1.3": true,
		"kitty(0.27.1)": false,
	} {
		if got := DrawsPlaceholdersIn(version, true); got != want {
			t.Errorf("DrawsPlaceholdersIn(%q, true) = %v, want %v", version, got, want)
		}
		// Without the server's capability a devtools pane is no different
		// from any other terminal that does not draw placeholders.
		if got, plain := DrawsPlaceholdersIn(version, false), DrawsPlaceholders(version); got != plain {
			t.Errorf("DrawsPlaceholdersIn(%q, false) = %v, want %v as DrawsPlaceholders", version, got, plain)
		}
	}
	if DrawsPlaceholders("devtools 0.9.0 mac") {
		t.Error("DrawsPlaceholders counts a devtools pane")
	}
}
