package main

import (
	"math/rand/v2"
	"slices"
)

// Each interval is a gap [start, limit) that neither interface has claimed.
// The bounded reorder queue limits the number of simultaneous gaps, even
// for files too large to enumerate all their parts.
type gap struct{ start, limit int64 }

type rangePicker struct {
	chunk, left, size int64
	gaps              []gap
	issued            int64
	random            func(int64) int64
}

func newRangePicker(size, chunk int64) *rangePicker {
	return &rangePicker{chunk: chunk, left: size, size: size,
		gaps: []gap{{0, size}}, random: rand.Int64N}
}

// Index an interval by unclaimed bytes, then align the selected position
// within it. Both interfaces sample positions across the file. Limit the
// number of distant pieces so Safari can keep consuming the ordered prefix.
func (p *rangePicker) take(path int, length, written int64) (start, end int64) {
	first := p.gaps[0].start
	issuedBytes := p.size - p.left
	offset := int64(0)
	p.issued++
	switch {
	case first == written, issuedBytes-written >= 24*p.chunk:
		// The next byte needed by Safari must always have a worker.
		// Under buffer pressure, close the remaining gaps first.
	case path == 0 && p.issued%3 == 1:
		// Reserve regular Ethernet requests for the earliest gaps.
	case issuedBytes-first < 8*p.chunk && p.random(3) == 0:
		offset = p.random(p.left)
	default:
		offset = p.random(min(p.left, 5*length))
	}
	i := 0
	for offset >= p.gaps[i].limit-p.gaps[i].start {
		offset -= p.gaps[i].limit - p.gaps[i].start
		i++
	}
	g := p.gaps[i]
	start = g.start + offset/length*length
	limit := start + min(length, g.limit-start)
	switch {
	case start == g.start && limit == g.limit:
		p.gaps = slices.Delete(p.gaps, i, i+1)
	case start == g.start:
		p.gaps[i].start = limit
	case limit == g.limit:
		p.gaps[i].limit = start
	default:
		p.gaps[i].limit = start
		p.gaps = slices.Insert(p.gaps, i+1, gap{limit, g.limit})
	}
	p.left -= limit - start
	return start, limit - 1
}
