//go:build cgo

package syntax

import (
	"bytes"
	"container/list"
	"hash/maphash"
	"sync"
)

// cache keeps the results of Highlight by language and content hash, least
// recently used first out. An entry is the spans of one source; the most
// recently used entries also keep the Doc that produced them, so that a
// source that only grew since (a streaming code block drawn on every frame)
// is not parsed from scratch: Highlight finds the Doc whose text is a prefix
// of the new source and appends the rest to it. A plain Doc keeps no text
// (doc_cgo.go); its text is the source of its entry, so it continues when
// the prefix of the new source of that length has the entry key's hash. A
// source that grew from one that went plain thus continues the plain Doc
// and is not parsed again on every frame.
//
// Bounds: at most maxEntries entries and maxSpans spans in all; at most
// maxDocs Docs, holding at most maxDocText bytes of text between them (a
// plain Doc holds none). A Doc leaving the cache, by eviction of its entry
// or by falling out of the Doc bounds, is closed there: its tree and
// parsers are freed, and its entry keeps the spans. A plain result (nil
// spans) is cached too, so a source that ran past its deadline is not
// parsed again on the next frame.
type cache struct {
	maxEntries, maxSpans, maxDocs, maxDocText int

	mu      sync.Mutex
	seed    maphash.Seed
	entries map[cacheKey]*cacheEntry
	lru     *list.List    // of *cacheEntry, the most recently used first
	docs    []*cacheEntry // the entries with a Doc, the most recently used first
	spans   int           // the spans of every entry
	docText int           // the text every Doc holds
}

// cacheKey identifies a source: its language, its length and its hash.
// Two different sources of one language and length collide with a
// probability of 2^-64; the cost of a collision is wrong colours, never a
// wrong byte.
type cacheKey struct {
	lang string
	n    int
	sum  uint64
}

type cacheEntry struct {
	key   cacheKey
	spans []Span
	doc   *Doc // nil when the entry keeps only its spans
	elem  *list.Element
}

// shared is the cache of Highlight. Its bounds keep it to a few MB: spans
// are 24 bytes, so maxSpans is 6 MB at most; a tree takes some tens of
// bytes per node.
var shared = newCache(512, 256<<10, 8, 1<<20)

func newCache(maxEntries, maxSpans, maxDocs, maxDocText int) *cache {
	return &cache{
		maxEntries: maxEntries, maxSpans: maxSpans, maxDocs: maxDocs, maxDocText: maxDocText,
		seed:    maphash.MakeSeed(),
		entries: map[cacheKey]*cacheEntry{},
		lru:     list.New(),
	}
}

// highlight returns the spans of src in the language of the canonical name
// lang, from the cache or by parsing. It holds the cache's lock while it
// parses, for at most ParseBudget.
func (c *cache) highlight(lang string, src []byte) []Span {
	k := cacheKey{lang: lang, n: len(src), sum: maphash.Bytes(c.seed, src)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[k]; e != nil {
		c.lru.MoveToFront(e.elem)
		c.touchDoc(e)
		return e.spans
	}

	// The Doc with the longest text that is a prefix of src continues;
	// its old entry keeps its spans.
	var d *Doc
	for _, e := range c.docs {
		if (d == nil || e.key.n > d.Len()) && c.continues(e, k, src) {
			d = e.doc
		}
	}
	if d != nil {
		c.detachDoc(d)
		d.Append(src[d.Len():])
	} else {
		d = NewDoc(lang)
		d.Append(src)
	}

	e := &cacheEntry{key: k, spans: d.Spans()}
	e.elem = c.lru.PushFront(e)
	c.entries[k] = e
	c.spans += len(e.spans)
	c.attachDoc(e, d)
	c.evict()
	return e.spans
}

// continues reports whether the source src, of key k, is the source of e,
// which has a Doc, with more appended. A Doc that still has its text
// compares it; a plain one, which has none, compares the hash of its
// entry's key with that of src's prefix of the same length.
func (c *cache) continues(e *cacheEntry, k cacheKey, src []byte) bool {
	if e.key.lang != k.lang || e.key.n >= k.n {
		return false
	}
	if e.doc.text != nil {
		return bytes.HasPrefix(src, e.doc.text)
	}
	return maphash.Bytes(c.seed, src[:e.key.n]) == e.key.sum
}

// attachDoc gives e the Doc d, the most recently used Doc, and closes the
// least recently used Docs past the bounds. A Doc whose text alone is over
// maxDocText is closed at once.
func (c *cache) attachDoc(e *cacheEntry, d *Doc) {
	if len(d.text) > c.maxDocText {
		d.Close()
		return
	}
	e.doc = d
	c.docText += len(d.text)
	c.docs = append([]*cacheEntry{e}, c.docs...)
	for len(c.docs) > c.maxDocs || c.docText > c.maxDocText {
		last := c.docs[len(c.docs)-1]
		c.dropDoc(last)
	}
}

// touchDoc moves e's Doc, if it has one, to the front of the Docs.
func (c *cache) touchDoc(e *cacheEntry) {
	if e.doc == nil {
		return
	}
	for i, x := range c.docs {
		if x == e {
			copy(c.docs[1:i+1], c.docs[:i])
			c.docs[0] = e
			return
		}
	}
}

// detachDoc takes the Doc d away from its entry without closing it.
func (c *cache) detachDoc(d *Doc) {
	for i, x := range c.docs {
		if x.doc == d {
			c.docText -= len(d.text)
			x.doc = nil
			c.docs = append(c.docs[:i], c.docs[i+1:]...)
			return
		}
	}
}

// dropDoc closes e's Doc; e keeps its spans.
func (c *cache) dropDoc(e *cacheEntry) {
	d := e.doc
	c.detachDoc(d)
	d.Close()
}

// evict removes the least recently used entries past the bounds, closing
// their Docs. The entry just added is never removed, so a source with more
// than maxSpans spans is still returned (and evicted by the next one).
func (c *cache) evict() {
	for c.lru.Len() > 1 && (c.lru.Len() > c.maxEntries || c.spans > c.maxSpans) {
		e := c.lru.Remove(c.lru.Back()).(*cacheEntry)
		delete(c.entries, e.key)
		c.spans -= len(e.spans)
		if e.doc != nil {
			c.dropDoc(e)
		}
	}
}
