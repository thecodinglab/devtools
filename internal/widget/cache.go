package widget

import "sort"

// The layout cache: boxes of elements that have a Key and a Version, so an
// unchanged transcript item is neither measured nor wrapped again. An entry
// holds one version of one key: its natural width and the boxes of the two
// sizes it was laid out at last (two, so a resize back and forth and a
// stretched second pass in a row both hit). A new version replaces the
// entry. A box that holds a scroll view is never cached (its content is the
// scroll state, not the version), and Scroll.Measure looks boxes up but
// adds none, so measuring every item at a new width leaves the boxes of
// the visible ones in place.
//
// Bound: after each frame at most cacheLimit entries stay; the ones used
// least recently go first. A frame that by itself uses more keeps them all
// until the next.

// cacheLimit is the number of entries kept between frames: far more than
// the items a screen shows, far fewer than a long transcript has.
const cacheLimit = 2048

// sizesPerEntry is the number of sizes an entry keeps a box for.
const sizesPerEntry = 2

type cacheEntry struct {
	version uint64
	natural int // the natural width plus one; 0 when not measured
	boxes   [sizesPerEntry]*Box
	used    uint64 // the frame that used the entry last
}

type cache struct {
	m     map[string]*cacheEntry
	frame uint64
}

// peek returns the entry of key at version v, or nil.
func (c *cache) peek(key string, v uint64) *cacheEntry {
	e := c.m[key]
	if e == nil || e.version != v {
		return nil
	}
	e.used = c.frame
	return e
}

// entry returns the entry of key at version v, made (replacing one of an
// older version) when there is none.
func (c *cache) entry(key string, v uint64) *cacheEntry {
	if e := c.peek(key, v); e != nil {
		return e
	}
	if c.m == nil {
		c.m = make(map[string]*cacheEntry)
	}
	e := &cacheEntry{version: v, used: c.frame}
	c.m[key] = e
	return e
}

// box returns the cached box of key at version v laid out w cells wide and
// h high, or with its own height for w when h is negative; nil when there
// is none. The two kinds never stand in for each other.
func (c *cache) box(key string, v uint64, w, h int) *Box {
	e := c.peek(key, v)
	if e == nil {
		return nil
	}
	for _, b := range e.boxes {
		// a box of the element's own height is not one laid out at a
		// height that happens to be the same: MinH can make it taller than
		// its children, and fills share an exact height, not their content
		if b != nil && b.w == w && b.fit == (h < 0) && (h < 0 || b.h == h) {
			return b
		}
	}
	return nil
}

// put keeps b as the most recent box of key at version v.
func (c *cache) put(key string, v uint64, b *Box) {
	e := c.entry(key, v)
	copy(e.boxes[1:], e.boxes[:sizesPerEntry-1])
	e.boxes[0] = b
}

// sweep ends a frame: when more than cacheLimit entries are kept, the ones
// used least recently are dropped down to cacheLimit, those of this frame
// last.
func (c *cache) sweep() {
	c.frame++
	if len(c.m) <= cacheLimit {
		return
	}
	type aged struct {
		key  string
		used uint64
	}
	all := make([]aged, 0, len(c.m))
	for k, e := range c.m {
		all = append(all, aged{k, e.used})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].used < all[j].used })
	for _, a := range all[:len(all)-cacheLimit] {
		if a.used+1 >= c.frame {
			break // used by the frame that just ended: kept
		}
		delete(c.m, a.key)
	}
}
