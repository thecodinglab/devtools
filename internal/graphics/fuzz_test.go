package graphics

import (
	"bytes"
	"reflect"
	"testing"
)

// fuzzLimits are bounds small enough for the fuzzer to reach every one.
var fuzzLimits = limits{image: 64, store: 100, images: 4, placements: 3}

// fuzzBudget is the budget of the fuzzer's two stores: less than the two
// could hold, so it evicts.
const fuzzBudget = 150

func FuzzApply(f *testing.F) {
	seeds := []string{
		"Ga=T,f=24,s=2,v=2,i=1,U=1,c=2,r=1;" + b64(pixels(2, 2)),
		"Ga=T,f=24,s=4,v=4,i=5,m=1;" + b64(pixels(4, 4))[:32] + "\nGm=0;" + b64(pixels(4, 4))[32:],
		"Ga=t,f=100,i=3;" + b64(pngData) + "\nGa=p,U=1,i=3,p=1\nGa=p,U=1,i=3,p=2\nGa=p,U=1,i=3,p=3\nGa=p,U=1,i=3,p=4",
		"Ga=q,i=31,s=1,v=1,f=24;AAAA\nGa=d,d=A\nGa=d,d=i,i=1,p=2",
		"Ga=T,t=f,i=2;L3RtcA==\nGa=T,I=4,f=24,s=1,v=1;AAAA\nGi=1,a=x",
		"Ga=t,f=32,s=4,v=4,i=9;" + b64(make([]byte, 64)) + "\n\x01Ga=t,f=32,s=4,v=4,i=9;" + b64(make([]byte, 64)),
		"Ga=t,f=24,s=1,v=1,i=1,o=z;AAAA\nGa=t,f=100,o=z,i=2;eJw=",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		b := newBudget(fuzzBudget)
		stores := []*Store{newStore(b, fuzzLimits), newStore(b, fuzzLimits)}
		for _, s := range stores {
			s.SetAnswer(true)
		}
		// A line is a command for the first store; one that starts with
		// 0x01 is for the second.
		for _, line := range bytes.Split(in, []byte("\n")) {
			s := stores[0]
			if len(line) > 0 && line[0] == 1 {
				s, line = stores[1], line[1:]
			}
			r := s.Handle(line)
			if r != nil && (!bytes.HasPrefix(r, []byte("\x1b_G")) || !bytes.HasSuffix(r, []byte("\x1b\\")) || bytes.Count(r, []byte("\x1b")) != 2) {
				t.Fatalf("%q was answered %q", line, r)
			}
			checkBounds(t, b, stores)
		}
		for _, s := range stores {
			r, err := unmarshal(s.Marshal(), newBudget(fuzzBudget), fuzzLimits)
			if err != nil {
				t.Fatalf("a store does not read back: %v", err)
			}
			if !reflect.DeepEqual(r.List(), s.List()) {
				t.Fatalf("read back as %+v, was %+v", r.List(), s.List())
			}
		}
	})
}

// checkBounds fails when a store or the budget holds more than its
// bounds, or the budget and the stores disagree.
func checkBounds(t *testing.T, b *Budget, stores []*Store) {
	t.Helper()
	var total int64
	for i, s := range stores {
		images, data, pending, placements := s.held()
		if images > fuzzLimits.images || data > fuzzLimits.store || pending > fuzzLimits.image || placements > fuzzLimits.placements {
			t.Fatalf("store %d holds %d images, %d bytes, %d pending, %d placements", i, images, data, pending, placements)
		}
		total += data
		for _, in := range s.List() {
			d, ok := s.Data(in.ID, in.DataGen)
			if !ok || len(d) != in.Size || int64(in.Size) > fuzzLimits.image || in.ID == 0 || in.PlaceGen < in.DataGen {
				t.Fatalf("store %d: %+v with %d bytes, %v", i, in, len(d), ok)
			}
		}
	}
	if used := b.Used(); used != total || used > fuzzBudget {
		t.Fatalf("the budget counts %d bytes, the stores hold %d", used, total)
	}
	var charged int64
	for _, s := range stores {
		s.mu.Lock()
		if s.pending != nil {
			charged += s.pending.charged
			if int64(cap(s.pending.data)) != s.pending.charged {
				t.Fatalf("a pending buffer of %d bytes is charged %d", cap(s.pending.data), s.pending.charged)
			}
		}
		s.mu.Unlock()
	}
	b.mu.Lock()
	pending := b.pending
	b.mu.Unlock()
	if pending != charged || pending > fuzzBudget {
		t.Fatalf("the budget counts %d pending bytes, the stores' buffers %d", pending, charged)
	}
}
