package main

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestBothPathsPickDistantRanges(t *testing.T) {
	for path := range 2 {
		p := newRangePicker(1024*progressPart, progressPart)
		p.random = func(n int64) int64 {
			if n == 3 {
				return 0
			}
			return n - 1
		}
		first, _ := p.take(0, progressPart, 0)
		next, end := p.take(path, progressPart, 0)
		if first != 0 || next != p.size-progressPart || end != p.size-1 {
			t.Fatalf("path %d did not reach final range after first: %d, %d-%d", path, first, next, end)
		}
	}
}

func TestMobileBudgetBacksOffAndRecovers(t *testing.T) {
	m := mobileBudget{last: time.Unix(0, 0)}
	sample := func(wired, mobile int64, want int) {
		t.Helper()
		received := [2]int64{m.bytes[0] + wired, m.bytes[1] + mobile}
		m.update(m.last.Add(rateWindow), received, 0)
		if m.limit != want {
			t.Fatalf("limit %d, want %d", m.limit, want)
		}
	}
	sample(100, 0, 2)
	sample(40, 15, 2)
	sample(40, 15, 1)
	sample(40, 15, 1)
	sample(40, 15, 0)
	sample(70, 10, 0)
	sample(90, 0, 2)
	sample(80, 40, 3)
}

func TestRangePickerWithoutScratch(t *testing.T) {
	for seed := range 20 {
		checkRangePicker(t, uint64(seed))
	}
}

func checkRangePicker(t *testing.T, seed uint64) {
	// Force short mobile requests to finish first, then finish Ethernet
	// in reverse order. Only a contiguous prefix can release RAM buffers.
	const window = 12
	const chunk = 16 * progressPart
	p := newRangePicker(80*chunk+1, chunk)
	p.random = rand.New(rand.NewPCG(seed, 1)).Int64N
	s := downloadSchedule{rate: [2]float64{16, 1}}
	type pending struct {
		path       int
		start, end int64
	}
	var active []pending
	ready := make(map[int64]int64)
	var written int64
	for written < p.size {
		for p.left > 0 && len(ready)+len(active) < window {
			path, length, ok := s.next(chunk)
			if !ok {
				break
			}
			start, end := p.take(path, length, written)
			if start > end || end-start >= length || start%progressPart != 0 {
				t.Fatalf("invalid range %d-%d for %d bytes", start, end, length)
			}
			s.active[path]++
			active = append(active, pending{path, start, end})
		}
		if len(active) == 0 {
			t.Fatalf("no worker can fill the gap at %d", written)
		}
		i := len(active) - 1
		if mobile := slices.IndexFunc(active, func(r pending) bool { return r.path == 1 }); mobile >= 0 {
			i = mobile
		}
		r := active[i]
		active = slices.Delete(active, i, i+1)
		s.active[r.path]--
		ready[r.start] = r.end + 1
		for ready[written] != 0 {
			next := ready[written]
			delete(ready, written)
			written = next
		}
	}
	if written != p.size || p.left > 0 || len(ready)+len(active) != 0 {
		t.Fatal("ranges failed to cover the file exactly")
	}
}
