package harness

import (
	"strings"
	"sync"
	"testing"
)

func TestTheRingKeepsOnlyTheNewestBytes(t *testing.T) {
	r := NewRing(8)
	if got := r.Bytes(); len(got) != 0 {
		t.Fatalf("a new ring holds %q", got)
	}
	steps := []struct{ write, want string }{
		{"abc", "abc"},
		{"defgh", "abcdefgh"}, // exactly full
		{"ij", "cdefghij"},    // wraps
		{"klmnop", "ijklmnop"},
		{"0123456789", "23456789"}, // longer than the ring
		{"", "23456789"},
		{"x", "3456789x"},
	}
	var total int64
	for _, s := range steps {
		n, err := r.Write([]byte(s.write))
		if n != len(s.write) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s.write, n, err)
		}
		total += int64(len(s.write))
		if got := string(r.Bytes()); got != s.want {
			t.Fatalf("after writing %q the ring holds %q, want %q", s.write, got, s.want)
		}
	}
	if r.Total() != total {
		t.Fatalf("Total = %d, want %d", r.Total(), total)
	}
}

func TestTheRingTakesWritesFromSeveralGoroutines(t *testing.T) {
	r := NewRing(64)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				r.Write([]byte("abcd"))
			}
		})
	}
	wg.Wait()
	if got := string(r.Bytes()); got != strings.Repeat("abcd", 16) {
		t.Fatalf("the ring holds %q after aligned writes", got)
	}
	if r.Total() != 8*100*4 {
		t.Fatalf("Total = %d", r.Total())
	}
}

func TestFramesCountKnownAndUnknownAndKeepTheUnknownOnlyWhenAsked(t *testing.T) {
	f := NewFrames(false)
	f.Known("assistant")
	f.Known("assistant")
	f.Unknown("system/brand_new", []byte(`{"type":"system"}`))
	c := f.Counts()
	if c.Known != 2 || c.Unknown != 1 {
		t.Fatalf("counts %+v", c)
	}
	if len(c.Kinds) != 2 || c.Kinds[0] != (KindCount{"assistant", 2}) || c.Kinds[1] != (KindCount{"system/brand_new", 1}) {
		t.Fatalf("kinds %+v", c.Kinds)
	}
	if f.Kept() != nil {
		t.Fatal("a counter that keeps nothing kept a frame")
	}

	k := NewFrames(true)
	k.Unknown("x", []byte(`{"a":1}`))
	k.Unknown("y", []byte(`{"b":2}`))
	if got := string(k.Kept()); got != "{\"a\":1}\n{\"b\":2}\n" {
		t.Fatalf("kept %q", got)
	}

	// A harness that names every frame differently does not grow the map
	// past the bound.
	for i := range 2 * maxKinds {
		k.Known(strings.Repeat("k", i+1))
	}
	if n := len(k.Counts().Kinds); n > maxKinds+1 {
		t.Fatalf("%d kinds counted by name, want at most %d and other", n, maxKinds)
	}
}

func TestDebugIsOnForAnyValueButEmptyAndZero(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "1": true, "yes": true} {
		t.Setenv(DebugEnv, v)
		if Debug() != want {
			t.Errorf("%s=%q: Debug() = %v", DebugEnv, v, !want)
		}
	}
}
