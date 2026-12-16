package fetch

import (
	"slices"
	"sort"
)

// span is the byte range [start, end).
type span struct{ start, end int64 }

func (s span) len() int64 { return s.end - s.start }

// ranges is a set of bytes kept as sorted, disjoint, non-adjacent spans.
type ranges []span

// add returns r with s added; it may reuse r's storage.
func (r ranges) add(s span) ranges {
	if s.start >= s.end {
		return r
	}
	i := sort.Search(len(r), func(i int) bool { return r[i].end >= s.start })
	j := i
	for j < len(r) && r[j].start <= s.end {
		s.start = min(s.start, r[j].start)
		s.end = max(s.end, r[j].end)
		j++
	}
	return slices.Replace(r, i, j, s)
}

func (r ranges) total() int64 {
	var n int64
	for _, s := range r {
		n += s.len()
	}
	return n
}

// missing returns the spans of [0, size) that r lacks.
func (r ranges) missing(size int64) []span {
	var out []span
	var at int64
	for _, s := range r {
		if s.start > at {
			out = append(out, span{at, s.start})
		}
		at = s.end
	}
	if at < size {
		out = append(out, span{at, size})
	}
	return out
}

// segment is one connection's share of the file: bytes [pos, end) are left,
// and [pos, claimed) of them are being written right now. end is -1 when the
// size is unknown.
type segment struct {
	pos, claimed, end int64
}

// plan hands the missing bytes out to connections. Its caller holds the
// download's lock.
type plan struct {
	minSplit int64
	queue    []span // not handed out yet
	active   []*segment
}

// newPlan cuts the missing spans into at least n pieces where it can, by
// halving the largest piece while it is at least 2×minSplit long.
func newPlan(missing []span, n int, minSplit int64) *plan {
	pieces := slices.Clone(missing)
	for len(pieces) < n {
		i := 0
		for j, p := range pieces {
			if p.len() > pieces[i].len() {
				i = j
			}
		}
		p := pieces[i]
		if p.len() < 2*minSplit {
			break
		}
		mid := p.start + p.len()/2
		pieces[i].end = mid
		pieces = slices.Insert(pieces, i+1, span{mid, p.end})
	}
	return &plan{minSplit: minSplit, queue: pieces}
}

// next hands a connection its next segment: the first piece not handed out
// yet, else the second half of the active segment with the most bytes left,
// when that is at least 2×minSplit. nil means there is nothing to hand out.
// The bytes claimed for a write in flight stay with their owner.
func (p *plan) next() *segment {
	if len(p.queue) > 0 {
		s := p.queue[0]
		p.queue = p.queue[1:]
		seg := &segment{pos: s.start, claimed: s.start, end: s.end}
		p.active = append(p.active, seg)
		return seg
	}
	var victim *segment
	for _, s := range p.active {
		if victim == nil || s.end-s.claimed > victim.end-victim.claimed {
			victim = s
		}
	}
	if victim == nil || victim.end-victim.claimed < 2*p.minSplit {
		return nil
	}
	mid := victim.claimed + (victim.end-victim.claimed)/2
	seg := &segment{pos: mid, claimed: mid, end: victim.end}
	victim.end = mid
	p.active = append(p.active, seg)
	return seg
}

// claim reserves up to n bytes at the segment's position for one write and
// returns where they go and how many fit before its end.
func (p *plan) claim(s *segment, n int64) (off, m int64) {
	m = n
	if s.end >= 0 {
		m = min(n, s.end-s.pos)
	}
	s.claimed = s.pos + m
	return s.pos, m
}

// commit records the claimed bytes as written.
func (p *plan) commit(s *segment) { s.pos = s.claimed }

func (p *plan) drop(s *segment) {
	p.active = slices.DeleteFunc(p.active, func(a *segment) bool { return a == s })
}
