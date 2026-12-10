package platform

import (
	"strings"
	"testing"
)

func TestPhysicalMemoryIsPositiveAndBelowAPetabyte(t *testing.T) {
	n, err := PhysicalMemory()
	if err != nil {
		t.Fatal(err)
	}
	// Every machine this runs on has at least 256 MiB and less than a
	// petabyte; a value outside that is a unit or a parsing mistake.
	if n < 256<<20 || n >= 1<<50 {
		t.Fatalf("PhysicalMemory() = %d bytes, want between 256 MiB and a petabyte", n)
	}
}

// meminfoFixture is the head of a /proc/meminfo of a Linux 6.18 VM with
// 12 GiB.
const meminfoFixture = `MemTotal:       12234516 kB
MemFree:        10954232 kB
MemAvailable:   11603392 kB
Buffers:           52244 kB
`

func TestMeminfoParsingReadsMemTotalInBytes(t *testing.T) {
	n, err := parseMeminfo(strings.NewReader(meminfoFixture))
	if err != nil || n != 12234516*1024 {
		t.Fatalf("parseMeminfo = %d, %v; want %d", n, err, 12234516*1024)
	}
	// MemTotal further down is found too.
	n, err = parseMeminfo(strings.NewReader("Foo: 1 kB\nMemTotal: 2 kB\n"))
	if err != nil || n != 2048 {
		t.Fatalf("parseMeminfo with MemTotal second = %d, %v; want 2048", n, err)
	}
	for name, text := range map[string]string{
		"no MemTotal":      "MemFree: 1 kB\n",
		"another unit":     "MemTotal: 1 MB\n",
		"no unit":          "MemTotal: 1\n",
		"not a number":     "MemTotal: lots kB\n",
		"overflowing":      "MemTotal: 99999999999999999999 kB\n",
		"empty":            "",
		"beyond the bound": strings.Repeat("x", maxMeminfo) + "\nMemTotal: 2 kB\n",
	} {
		if n, err := parseMeminfo(strings.NewReader(text)); err == nil {
			t.Errorf("%s: parseMeminfo = %d, want an error", name, n)
		}
	}
}
