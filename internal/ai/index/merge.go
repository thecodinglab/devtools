package index

import (
	"slices"
	"strings"
)

// Merging the pages of several machines (section 2 of docs/ai-plan.md,
// "Machines"; capability ai-index of the server protocol). A search across
// machines asks each machine for one page with the same cursor and limit,
// and Merge makes one page of them: newest first in the order of
// sortResults, ties by the Ref's text, then by the machine and then this
// machine's result before another's, cut at the limit. Its Next is the position of the last result kept, the same
// opaque cursor List makes, so that it goes unchanged to every machine for
// the next page.
//
// Paging the merge so pages like the one list of every machine's
// conversations: each machine's page holds its first limit results after
// the cursor, so the first limit of the union are all among the pages, and
// every result of a machine that its page left out comes after its page's
// last. A machine's page may hold fewer than limit and still have more:
// ToWire leaves out the conversations that would pass the bound of the
// wire, and an answer of another machine is whatever it sent. So the
// merge keeps no result after the last of any page that has more (its
// bound): one of that machine's results left out could come before it,
// and the next page, which starts after the merge's last, would skip it.
// Every page that has more and holds a result after the cursor bounds
// the merge, and the newest result of all is never after a bound, so a
// merge of any result keeps at least one. A machine whose page had more,
// or a merge that cut, gives a Next; the next page starts after the last
// result kept on every machine alike.
//
// The position is a time and a Ref, without the machine: two machines'
// results of the same Ref and Updated to the nanosecond (the same Claude
// session in a home two machines share) are one position. A cut never
// falls between them: the page ends before the first of them, or, when
// they open the page, after the last, which makes that page longer than
// the limit by as many of them as there are machines.

// Merge merges the pages of several machines into one page of at most
// limit results (0 or less is DefaultLimit, more than MaxLimit is
// MaxLimit) after the cursor, with the notices of every page in the order
// of the pages. A result at or before the cursor's position is left out,
// as is one a page repeats (the same Ref of the same machine, from this
// machine's index or from another's answer alike, Result.Remote); a
// cursor that does not decode is the start. Every Result is that of its
// page, not a copy of its text.
func Merge(limit int, cursor string, pages ...Results) Results {
	limit = mergeLimit(limit)
	after, _ := decodeCursor(cursor)
	all, out := mergeable(after, pages)

	end := min(limit, len(all))
	if end < len(all) {
		if samePosition(all[end-1], all[end]) {
			// The cut would fall inside one position: back to its first
			// result, or past its last when it opens the page.
			start := end - 1
			for start > 0 && samePosition(all[start-1], all[end]) {
				start--
			}
			if start > 0 {
				end = start
			} else {
				for end < len(all) && samePosition(all[end], all[0]) {
					end++
				}
			}
		}
	}
	out.Items = append(out.Items, all[:end]...)
	// A page of no result has no Next: there is no position to go on
	// from, and a machine that gave nothing after the cursor and still
	// says it has more is not asked again.
	if end > 0 && (end < len(all) || anyNext(pages)) {
		last := all[end-1]
		out.Next = encodeCursor(position{Updated: last.Updated.UnixNano(), Ref: last.Ref.String()})
	}
	return out
}

// MergeFirst merges the pages of several machines, each the first page of
// its machine, into their first limit results (as Merge bounds it), for a
// caller that shows one page and asks for no other, as devtools ai list
// --machines does. It differs from Merge in its cut only: it has no
// cursor to keep a position whole for, so it cuts at exactly limit, the
// copies of one position on several machines in the order of their
// machines, this machine's before another's of the same name. Its Next is
// always "": more reports whether more results matched than it holds, a
// cut at limit or a page that has more.
func MergeFirst(limit int, pages ...Results) (res Results, more bool) {
	all, out := mergeable(nil, pages)
	end := min(mergeLimit(limit), len(all))
	out.Items = append(out.Items, all[:end]...)
	return out, end < len(all) || anyNext(pages)
}

func mergeLimit(limit int) int {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return min(limit, MaxLimit)
}

// mergeable is every result of the pages a merge after the cursor may
// keep, in the order of the merge, and the page of the merge with the
// notices of every page and no result yet. A result is left out when it
// is at or before the cursor, when a page repeats it, or when it comes
// after the bound of a page that has more (mergeBound).
func mergeable(after *position, pages []Results) ([]Result, Results) {
	type key struct {
		ref, machine string
		remote       bool
	}
	seen := map[key]bool{}
	var all []Result
	out := Results{Items: []Result{}}
	for _, p := range pages {
		out.Notices = append(out.Notices, p.Notices...)
		for _, r := range p.Items {
			k := key{r.Ref.String(), r.Machine, r.Remote}
			if seen[k] || after != nil && !after.before(r) {
				continue
			}
			seen[k] = true
			all = append(all, r)
		}
	}
	if bound, ok := mergeBound(after, pages); ok {
		all = slices.DeleteFunc(all, func(r Result) bool { return comparePosition(r, bound) > 0 })
	}
	slices.SortStableFunc(all, compareMerged)
	return all, out
}

// compareMerged is the order of a merge: that of sortResults, then the
// machine, then this machine's result before another's: a machine of the
// config may have this machine's name.
func compareMerged(a, b Result) int {
	if d := comparePosition(a, b); d != 0 {
		return d
	}
	if d := strings.Compare(a.Machine, b.Machine); d != 0 {
		return d
	}
	switch {
	case a.Remote == b.Remote:
		return 0
	case b.Remote:
		return -1
	}
	return 1
}

// mergeBound is the earliest of the bounds of the pages that have more:
// the last result of each such page after the cursor, in the order of
// positions. A page that has more but holds no result after the cursor
// bounds nothing, and ok is false when no page bounds the merge.
func mergeBound(after *position, pages []Results) (bound Result, ok bool) {
	for _, p := range pages {
		if p.Next == "" {
			continue
		}
		var last Result
		has := false
		for _, r := range p.Items {
			if after != nil && !after.before(r) {
				continue
			}
			if !has || comparePosition(r, last) > 0 {
				last, has = r, true
			}
		}
		if has && (!ok || comparePosition(last, bound) < 0) {
			bound, ok = last, true
		}
	}
	return bound, ok
}

// comparePosition compares the positions of two results in the order of
// sortResults, without the machine: negative when a comes first.
func comparePosition(a, b Result) int {
	if d := b.Updated.Compare(a.Updated); d != 0 {
		return d
	}
	return strings.Compare(a.Ref.String(), b.Ref.String())
}

// samePosition reports whether two results are at one position of the
// cursor: the same Updated, to the nanosecond, and the same Ref.
func samePosition(a, b Result) bool {
	return a.Updated.UnixNano() == b.Updated.UnixNano() && a.Ref == b.Ref
}

func anyNext(pages []Results) bool {
	for _, p := range pages {
		if p.Next != "" {
			return true
		}
	}
	return false
}
