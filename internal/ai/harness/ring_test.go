package harness

import (
	"fmt"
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

func TestAZeroByteWriteLeavesTheRingAsItWas(t *testing.T) {
	r := NewRing(8)
	if n, err := r.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) = %d, %v", n, err)
	}
	if b := r.Bytes(); len(b) != 0 || r.Total() != 0 {
		t.Fatalf("a fresh ring after an empty write holds %q, total %d", b, r.Total())
	}
	r.Write([]byte("abc"))
	r.Write([]byte{})
	r.Write([]byte("de"))
	if b := r.Bytes(); string(b) != "abcde" || r.Total() != 5 {
		t.Fatalf("before the first wrap: %q, total %d", b, r.Total())
	}
	// At the end of the buffer, an empty write does not wrap it either.
	r.Write([]byte("fgh"))
	r.Write(nil)
	if b := r.Bytes(); string(b) != "abcdefgh" {
		t.Fatalf("a full ring: %q", b)
	}
}

func TestFramesKeepNoLongKindByName(t *testing.T) {
	f := NewFrames(false)
	f.Known("assistant")
	// A harness that sends long distinct kinds, each well under a frame,
	// does not make the counter keep them.
	for i := range 2 * maxKinds {
		f.Unknown(fmt.Sprintf("%d/%s", i, strings.Repeat("k", 4<<10)), nil)
	}
	c := f.Counts()
	retained := 0
	for _, k := range c.Kinds {
		retained += len(k.Kind)
	}
	if retained > maxKinds*maxKindLen {
		t.Fatalf("the counter keeps %d bytes of kinds, want at most %d", retained, maxKinds*maxKindLen)
	}
	if len(c.Kinds) != 2 || c.Kinds[0] != (KindCount{"other", 2 * maxKinds}) {
		t.Fatalf("long kinds are not counted under other: %+v", c.Kinds)
	}
	if c.Unknown != 2*maxKinds {
		t.Fatalf("unknown %d", c.Unknown)
	}
}
