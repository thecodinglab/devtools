package graphics

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pngOf is PNG data of n bytes: the signature, then zeros. Every image of
// a test may share it, since a store never changes the data it keeps.
func pngOf(n int) []byte {
	b := make([]byte, n)
	copy(b, pngSignature)
	return b
}

func TestTheBudgetEvictsTheOldestImageOfAnyStoreAboveOneHundredTwentyEightMiB(t *testing.T) {
	b := NewBudget()
	big := pngOf(ImageMax)
	stores := make([]*Store, 5)
	changes := make([]int, len(stores))
	for i := range stores {
		stores[i] = NewStore(b)
		stores[i].OnChange(func() { changes[i]++ })
	}
	// Four images of 32 MiB, one per store, fill the budget exactly.
	for i := range 4 {
		if r := stores[i].Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: uint32(10 + i), Payload: big}); string(r) != okReply(uint32(10+i)) {
			t.Fatalf("store %d answered %q", i, r)
		}
	}
	if b.Used() != BudgetMax {
		t.Fatalf("the budget holds %d bytes, want %d", b.Used(), BudgetMax)
	}
	// The first store transmits again under another id: its image is now
	// the newest, so the second store's is the oldest.
	stores[0].Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 99, Payload: big})
	if len(stores[0].List()) != 1 || stores[0].List()[0].ID != 99 {
		t.Fatalf("the first store keeps %+v", stores[0].List())
	}
	clear(changes)
	// One more byte than the budget has evicts the oldest image of any
	// store, quietly: only that store's OnChange fires.
	if r := stores[4].Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 7, Payload: pngOf(100)}); string(r) != okReply(7) {
		t.Fatalf("the fifth store answered %q", r)
	}
	if len(stores[1].List()) != 0 {
		t.Fatalf("the oldest image was not evicted: %+v", stores[1].List())
	}
	for i, want := range []int{0, 1, 0, 0, 1} {
		if changes[i] != want {
			t.Errorf("store %d saw %d changes, want %d", i, changes[i], want)
		}
	}
	for _, i := range []int{0, 2, 3, 4} {
		if len(stores[i].List()) != 1 {
			t.Errorf("store %d keeps %+v", i, stores[i].List())
		}
	}
	if want := int64(3*ImageMax + 100); b.Used() != want {
		t.Fatalf("the budget holds %d bytes, want %d", b.Used(), want)
	}
	// A store that is closed gives its bytes back.
	stores[2].Close()
	if want := int64(2*ImageMax + 100); b.Used() != want {
		t.Fatalf("after a close the budget holds %d bytes, want %d", b.Used(), want)
	}
}

func TestAReservationLetGoBeforeItsImageIsKeptKeepsNothing(t *testing.T) {
	b := newBudget(10)
	s := newStore(b, limits{image: 10, store: 10, images: 4, placements: 4})
	other := newStore(b, limits{image: 10, store: 10, images: 4, placements: 4})
	// A reservation of s that the budget let go before s kept its image:
	// the eviction finds no image under the ticket and changes nothing,
	// and held tells insert not to keep the image.
	tk := b.reserve(s, 5, 6)
	b.reserve(other, 6, 6)
	if b.held(tk) {
		t.Fatal("the older reservation is still held past the limit")
	}
	if len(s.List()) != 0 || b.Used() != 6 {
		t.Fatalf("store %+v, budget %d", s.List(), b.Used())
	}
	b.release(tk) // a ticket let go twice is ignored
	if b.Used() != 6 {
		t.Fatalf("budget %d after a second release", b.Used())
	}
}

func TestStoresUnderOneBudgetNeverWaitOnEachOther(t *testing.T) {
	// Many stores transmit at once under a budget that holds three of
	// their images: every transmit evicts another store's image, whose
	// OnChange reads that store. Run with -race; a lock taken in the wrong
	// order hangs here.
	b := newBudget(3 * 64)
	lim := limits{image: 64, store: 128, images: 4, placements: 4}
	const n = 8
	stores := make([]*Store, n)
	var calls atomic.Int64
	for i := range stores {
		s := newStore(b, lim)
		s.OnChange(func() { calls.Add(1); _ = s.List() })
		stores[i] = s
	}
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 300 {
				s.Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: uint32(k%5 + 1), Payload: pngOf(64)})
				if k%7 == i%7 {
					s.Apply(Command{Action: 'd', Delete: 'I', ID: uint32(k%5 + 1)})
				}
			}
		}()
	}
	wg.Wait()
	var total int64
	for i, s := range stores {
		_, data, _, _ := s.held()
		total += data
		if data > lim.store {
			t.Errorf("store %d holds %d bytes", i, data)
		}
	}
	if total != b.Used() || total > 3*64 {
		t.Fatalf("the stores hold %d bytes, the budget counts %d", total, b.Used())
	}
	if calls.Load() == 0 {
		t.Fatal("no change was reported")
	}
}

func TestNewBudgetOfTakesALimitUpToBudgetMax(t *testing.T) {
	for _, c := range []struct{ max, want int64 }{{1000, 1000}, {BudgetMax, BudgetMax}, {0, BudgetMax}, {-1, BudgetMax}, {BudgetMax + 1, BudgetMax}} {
		if got := NewBudgetOf(c.max).max; got != c.want {
			t.Errorf("NewBudgetOf(%d) is a budget of %d, want %d", c.max, got, c.want)
		}
	}
}

func TestAnEvictionStaysCountedUntilItsImageIsGoneAndNotifiesOnlyThen(t *testing.T) {
	// The victim store holds an image of 10 bytes and one of 90 under a
	// budget of 100. A transmit of 20 evicts both. The victim's OnChange
	// blocks: by then both images are out and the budget counts them no
	// more, so another store's transmit of 80 meanwhile neither waits nor
	// takes the stores past the budget.
	b := newBudget(100)
	lim := limits{image: 100, store: 100, images: 4, placements: 4}
	victim, mover, other := newStore(b, lim), newStore(b, lim), newStore(b, lim)
	victim.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 1, Payload: pngOf(10)})
	victim.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 2, Payload: pngOf(90)})
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	victim.OnChange(func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	stores := []*Store{victim, mover, other}
	live := func() (total int64) {
		for _, s := range stores {
			_, data, _, _ := s.held()
			total += data
		}
		return total
	}
	moved := make(chan struct{})
	go func() {
		defer close(moved)
		mover.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 3, Payload: pngOf(20)})
	}()
	<-entered
	if n := len(victim.List()); n != 0 {
		t.Errorf("the victim's OnChange runs while it still holds %d images", n)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		other.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 4, Payload: pngOf(80)})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("a transmit waited for another store's OnChange")
	}
	if total := live(); total > 100 || b.Used() > 100 {
		t.Errorf("with an OnChange held, the stores hold %d bytes and the budget counts %d, over 100", total, b.Used())
	}
	close(release)
	<-moved
	if total := live(); total != b.Used() || total > 100 {
		t.Fatalf("the stores hold %d bytes, the budget counts %d", total, b.Used())
	}
}
