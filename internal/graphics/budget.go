package graphics

import (
	"container/list"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// BudgetMax is the most bytes of image data every store under one Budget
// holds together: 128 MiB.
const BudgetMax = 128 << 20

// Budget bounds the image data of every store that shares it. Each image
// a store keeps holds a reservation of its size, taken in the order the
// images were transmitted; when a new reservation would take the total
// past the budget's limit, the reservations of the least recently
// transmitted images, of any store, are let go and their images evicted
// quietly (no reply goes to any program) until it fits. A reservation of
// more than the limit is never made and evicts nothing: the store refuses
// such an image first, as over the bound of one image (imageMax), and
// reserve refuses it too, for an image a live upgrade brought.
//
// An evicted reservation stays counted until its image is out of its
// store, and no other reservation is made meanwhile, so the data the
// stores hold is never more than the count, nor the count more than the
// limit. Stores learn of their evictions (OnChange) only after that.
//
// The tickets are the order of transmits across every store: a live
// upgrade carries each image's ticket (Marshal), and the new image's
// budget takes the images back under the same tickets (restore), so the
// first eviction after an upgrade takes the image it would have taken
// before, whatever order the panes are adopted in.
//
// The buffers of commands still arriving are bounded apart from the
// images: those of the transmits in chunks and the capture buffers of
// the panes' terminals past the 64 KiB each keeps (HoldBuffer), together
// at most the same limit, so what a budget bounds is at most twice its
// limit.
//
// Lock order: the budget's lock is never held while a store's lock is
// taken. A store calls reserve without its own lock, since an eviction
// takes the victim's lock and the victim may be that store; release,
// held, pend and unpend may be called with a store's lock held. A
// reserve that waits for another's evictions holds no store's lock, and
// those evictions take only the victims' locks. So two stores never
// wait on each other.
type Budget struct {
	mu       sync.Mutex
	evicted  sync.Cond // on mu: signalled when evicting falls back to 0
	max      int64
	used     int64                    // the sizes of the reservations held or being evicted
	evicting int64                    // of used, the sizes of reservations whose images are being evicted
	pending  int64                    // the capacity of the buffers of commands still arriving, at most max
	next     uint64                   // the last ticket handed out; tickets never repeat
	order    *list.List               // of *reservation, oldest transmit first
	byTkt    map[uint64]*list.Element // ticket -> its element of order
}

// reservation is the size of one image of one store under a ticket.
type reservation struct {
	ticket uint64
	store  *Store
	id     uint32
	size   int64
}

// NewBudget is a budget of BudgetMax bytes for the stores of one server.
func NewBudget() *Budget { return newBudget(BudgetMax) }

// NewBudgetOf is a budget of max bytes, for the tests of the packages
// that hand a budget to their stores (internal/pane): a limit of 0 or
// less, or past BudgetMax, is BudgetMax.
func NewBudgetOf(max int64) *Budget {
	if max <= 0 || max > BudgetMax {
		max = BudgetMax
	}
	return newBudget(max)
}

// newBudget is a budget of max bytes (tests take a smaller one).
func newBudget(max int64) *Budget {
	b := &Budget{max: max, order: list.New(), byTkt: map[uint64]*list.Element{}}
	b.evicted.L = &b.mu
	return b
}

// Used is the bytes reserved by every store under the budget.
func (b *Budget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// reserve takes size bytes for the image id of s under a new ticket and
// returns it; a ticket whose reservation is not held (held) when size is
// over the limit, since such a reservation is never made. It is called
// without s's lock.
func (b *Budget) reserve(s *Store, id uint32, size int64) uint64 {
	t, _ := b.reserveAt(s, id, size, 0)
	return t
}

// restore takes size bytes for the image id of s under ticket, the
// ticket the image had in the budget of the server image that marshalled
// it, so the order of transmits across stores goes on (Unmarshal). It
// fails, reserving nothing, when ticket is 0 or held already. Tickets
// handed out afterwards come after it.
func (b *Budget) restore(s *Store, id uint32, size int64, ticket uint64) error {
	if ticket == 0 {
		return errors.New("a ticket of 0")
	}
	_, err := b.reserveAt(s, id, size, ticket)
	return err
}

// reserveAt is reserve under ticket, or a new ticket when ticket is 0. It
// first waits for the evictions of another reserve to end. The
// reservation goes into the order by its ticket (a new one last); then
// the oldest reservations are let go until the total fits the limit. A
// new ticket is last, so it is let go only when nothing else is left and
// size alone is over the limit, which is refused before anything is
// evicted; a restored ticket may be older than others and goes like any
// of them. The reservations let go stay counted while their stores evict
// the images, outside the budget's lock, and once every one is out the
// count drops, waiting reserves go on, and each store that lost an image
// is notified, once.
func (b *Budget) reserveAt(s *Store, id uint32, size int64, ticket uint64) (uint64, error) {
	b.mu.Lock()
	for b.evicting > 0 {
		b.evicted.Wait()
	}
	if ticket == 0 {
		b.next++
		ticket = b.next
	} else if _, ok := b.byTkt[ticket]; ok {
		b.mu.Unlock()
		return 0, fmt.Errorf("the ticket %d twice", ticket)
	}
	b.next = max(b.next, ticket)
	if size > b.max {
		b.mu.Unlock()
		return ticket, nil
	}
	r := &reservation{ticket: ticket, store: s, id: id, size: size}
	at := b.order.Back()
	for at != nil && at.Value.(*reservation).ticket > ticket {
		at = at.Prev()
	}
	if at == nil {
		b.byTkt[ticket] = b.order.PushFront(r)
	} else {
		b.byTkt[ticket] = b.order.InsertAfter(r, at)
	}
	b.used += size
	var victims []*reservation
	for b.used-b.evicting > b.max {
		e := b.order.Front()
		v := e.Value.(*reservation)
		b.order.Remove(e)
		delete(b.byTkt, v.ticket)
		if v == r {
			// Not in its store yet: it is only uncounted, and the store
			// keeps nothing of it (held).
			b.used -= size
			continue
		}
		b.evicting += v.size
		victims = append(victims, v)
	}
	b.mu.Unlock()
	if len(victims) == 0 {
		return ticket, nil
	}
	var changed []*Store
	for _, v := range victims {
		if v.store.evict(v.id, v.ticket) && !slices.Contains(changed, v.store) {
			changed = append(changed, v.store)
		}
	}
	b.mu.Lock()
	b.used -= b.evicting
	b.evicting = 0
	b.evicted.Broadcast()
	b.mu.Unlock()
	for _, st := range changed {
		st.notify()
	}
	return ticket, nil
}

// release lets the reservation of ticket go; a ticket already let go is
// ignored. It may be called with a store's lock held.
func (b *Budget) release(ticket uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := b.byTkt[ticket]; ok {
		b.used -= e.Value.(*reservation).size
		b.order.Remove(e)
		delete(b.byTkt, ticket)
	}
}

// HoldBuffer counts n more bytes of a buffer that collects a command
// still arriving outside any store, the capture buffer of a pane's
// terminal (vt.Options.GraphicsHold), and reports false, counting
// nothing, when the buffers of every command still arriving would pass
// the limit. It is safe from any goroutine.
func (b *Budget) HoldBuffer(n int64) bool { return b.pend(n) }

// FreeBuffer lets n bytes counted by HoldBuffer go.
func (b *Budget) FreeBuffer(n int64) { b.unpend(n) }

// Buffered is the bytes of the buffers of every command still arriving:
// the transmits in chunks of the stores and those HoldBuffer counts.
func (b *Budget) Buffered() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

// pend counts n more bytes of the buffers of commands still arriving, and
// reports false, counting nothing, when that would pass the limit. It may
// be called with a store's lock held.
func (b *Budget) pend(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending+n > b.max {
		return false
	}
	b.pending += n
	return true
}

// unpend lets n bytes counted by pend go. It may be called with a store's
// lock held.
func (b *Budget) unpend(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	b.pending -= n
	b.mu.Unlock()
}

// held reports whether the reservation of ticket is still held: an image
// whose reservation was let go between reserve and its insertion is not
// kept. It may be called with a store's lock held.
func (b *Budget) held(ticket uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.byTkt[ticket]
	return ok
}
