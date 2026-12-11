package fleet

import (
	"encoding/base64"
	"slices"
	"strconv"
	"testing"
	"time"

	"devtools/internal/graphics"
	"devtools/internal/proto"
)

// weighed is an image update whose message is n bytes long; mark tells
// it from the others.
func weighed(n int, mark string) Update {
	body := make([]byte, n)
	return Update{Kind: Image, Notice: mark, Frame: proto.Msg{T: proto.TypeImagePut, Body: body}}
}

// boundPipe is a pipe of capacity 4 whose image updates are bounded to
// limit bytes; resumed counts the calls of the bound's resumed.
func boundPipe(t *testing.T, limit int) (p *pipe[Update], resumed chan struct{}) {
	t.Helper()
	resumed = make(chan struct{}, 16)
	b := &pipeBound[Update]{
		weigh: func(u Update) int {
			if u.Kind != Image {
				return 0
			}
			return len(u.Frame.Body)
		},
		limit:   limit,
		reset:   Update{Kind: ImagesLost},
		isReset: func(u Update) bool { return u.Kind == ImagesLost },
		resumed: func() { resumed <- struct{}{} },
	}
	p = newBoundPipe(4, func(u Update) bool { return u.Kind == Summary }, b)
	t.Cleanup(p.close)
	return p, resumed
}

// books is what the pipe counts of its image updates, and how many
// values wait in its queue.
func books(p *pipe[Update]) (weight, queued int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.qWeight + p.flight + p.sentWeight, len(p.q)
}

// settle waits until the pipe's goroutine filled the channel as far as it
// can.
func settle(t *testing.T, p *pipe[Update], want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(p.out) < want {
		if time.Now().After(deadline) {
			t.Fatalf("the channel holds %d values, want %d", len(p.out), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// mark names an update for the tests: its kind, and the mark of an image.
func mark(u Update) string {
	switch u.Kind {
	case Image:
		return u.Notice
	case ImagesLost:
		return "lost"
	}
	return u.Notice
}

// TestImageUpdatesThatTheClientDoesNotTakeAreBounded: a client that takes
// nothing while a program keeps replacing its image makes the pipe keep
// at most the bound of image updates, whatever comes; every other update
// stays, in order. Past the bound the images that wait are dropped for an
// ImagesLost, and the images that come until it reached the channel are
// dropped too; then the bound's resumed is called, once, and images pass
// again.
func TestImageUpdatesThatTheClientDoesNotTakeAreBounded(t *testing.T) {
	p, resumed := boundPipe(t, 14)
	p.put(Update{Kind: Notice, Notice: "f0"})
	p.put(weighed(4, "i1"))
	p.put(weighed(4, "i2"))
	p.put(Update{Kind: Notice, Notice: "f1"})
	settle(t, p, 4)
	p.put(weighed(4, "i3")) // waits in the queue: 8 in the channel, 4 here
	p.put(Update{Kind: Notice, Notice: "f2"})
	// i4 would make 16: i3 is dropped, and so is everything after it
	for i := range 1000 {
		p.put(weighed(4, "i"+strconv.Itoa(4+i)))
		if w, q := books(p); w > 14 || q > 2 {
			t.Fatalf("after %d more images the pipe keeps %d bytes of images and %d values in its queue", i+1, w, q)
		}
	}
	p.put(Update{Kind: Notice, Notice: "f3"})
	select {
	case <-resumed:
		t.Fatal("resumed before ImagesLost reached the channel")
	default:
	}
	var got []string
	for range 7 {
		got = append(got, mark(<-p.out))
	}
	want := []string{"f0", "i1", "i2", "f1", "f2", "lost", "f3"}
	if !slices.Equal(got, want) {
		t.Fatalf("the client got %q, want %q", got, want)
	}
	select {
	case <-resumed:
	case <-time.After(5 * time.Second):
		t.Fatal("resumed was not called once ImagesLost reached the channel")
	}
	p.put(weighed(4, "again"))
	if u := <-p.out; mark(u) != "again" {
		t.Fatalf("after ImagesLost the client got %q, want the next image", mark(u))
	}
	select {
	case <-resumed:
		t.Fatal("resumed was called twice")
	case u := <-p.out:
		t.Fatalf("an extra update %q", mark(u))
	case <-time.After(20 * time.Millisecond):
	}
}

// TestImageUpdatesTheClientTookNoLongerCount: what the client took leaves
// the books, so a client that keeps up never sees ImagesLost.
func TestImageUpdatesTheClientTookNoLongerCount(t *testing.T) {
	p, resumed := boundPipe(t, 10)
	for i := range 100 {
		p.put(weighed(4, "i"+strconv.Itoa(i)))
		p.put(weighed(4, "j"+strconv.Itoa(i)))
		for _, want := range []string{"i" + strconv.Itoa(i), "j" + strconv.Itoa(i)} {
			if u := <-p.out; mark(u) != want {
				t.Fatalf("the client got %q, want %q", mark(u), want)
			}
		}
	}
	if len(resumed) != 0 {
		t.Fatal("images were dropped for a client that took them")
	}
}

// TestTheFleetBoundsItsImageUpdatesAndAsksForThemAgain: the fleet's pipe
// is bound by imageBacklog, which is above the messages of every image a
// server keeps, so that what a resend brings fits; once ImagesLost reached
// the channel, image.resend is posted to the loop as the client's Input.
func TestTheFleetBoundsItsImageUpdatesAndAsksForThemAgain(t *testing.T) {
	if all := base64.StdEncoding.EncodedLen(graphics.BudgetMax); imageBacklog < all+all/64 {
		t.Fatalf("imageBacklog %d is not above the %d bytes of base64 of every image a server keeps", imageBacklog, all)
	}
	f := New(Options{})
	t.Cleanup(f.updates.close)
	third := weighed(imageBacklog/3, "")
	for range 3 {
		f.update(third)
	}
	settle(t, f.updates, 3)
	f.update(third)
	var got []UpdateKind
	for range 4 {
		got = append(got, (<-f.Updates()).Kind)
	}
	if want := []UpdateKind{Image, Image, Image, ImagesLost}; !slices.Equal(got, want) {
		t.Fatalf("the client got %v, want three images and ImagesLost", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.inbox)
		f.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d posts to the loop after ImagesLost, want the image.resend", n)
		}
		time.Sleep(time.Millisecond)
	}
}
