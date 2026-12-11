package main

import (
	"slices"
	"time"
)

const (
	rateWindow = 3 * time.Second
	maxPoints  = 512
)

type speedPoint [3]float64 // active seconds, Ethernet Mbit/s, USB Mbit/s

func (p speedPoint) rates() [3]float64 {
	return [3]float64{p[1], p[2], p[1] + p[2]}
}

type speedChart struct {
	ID     string       `json:"id"`
	Points []speedPoint `json:"points"`
}

type byteMark struct {
	at    time.Duration
	bytes [2]int64 // cumulative counts immediately before this part arrived
}

type speedHistory struct {
	points []speedPoint
	recent []byteMark
	next   time.Duration
}

// Advance before adding bytes so missed seconds see the counters as they
// stood at each boundary, even when Safari suspends dashboard polling.
func (h *speedHistory) record(at time.Duration, bytes [2]int64) {
	h.advance(at, bytes)
	h.recent = append(h.recent, byteMark{at, bytes})
}

func (h *speedHistory) advance(at time.Duration, bytes [2]int64) {
	if h.next == 0 {
		h.next = rateWindow
	}
	for h.next <= at {
		h.sample(h.next, bytes)
		h.next += time.Second
		// After a prolonged stall, the remaining interval is a flat zero.
		if len(h.recent) == 0 && at-h.next > maxPoints*time.Second {
			h.next = at.Truncate(time.Second)
		}
	}
}

func (h *speedHistory) rates(at time.Duration, bytes [2]int64) [2]float64 {
	for len(h.recent) > 0 && h.recent[0].at < at-rateWindow {
		h.recent = h.recent[1:]
	}
	if len(h.recent) == 0 || at <= 0 {
		return [2]float64{}
	}
	base := h.recent[0].bytes
	seconds := min(at, rateWindow).Seconds()
	return [2]float64{
		float64(bytes[0]-base[0]) * 8 / 1e6 / seconds,
		float64(bytes[1]-base[1]) * 8 / 1e6 / seconds,
	}
}

func (h *speedHistory) live(at time.Duration, bytes [2]int64) [2]float64 {
	h.advance(at, bytes)
	if at < rateWindow {
		return h.rates(at, bytes)
	}
	last := h.points[len(h.points)-1]
	return [2]float64{last[1], last[2]}
}

func (h *speedHistory) finish(at time.Duration, bytes [2]int64) {
	h.advance(at, bytes)
	// Include the final partial second, or a single average for a short file.
	h.sample(at, bytes)
}

func (h *speedHistory) sample(at time.Duration, bytes [2]int64) {
	rates := h.rates(at, bytes)
	p := speedPoint{at.Seconds(), rates[0], rates[1]}
	if n := len(h.points); n > 0 && h.points[n-1][0] == p[0] {
		h.points[n-1] = p
		return
	}
	if len(h.points) == maxPoints {
		h.compact()
	}
	h.points = append(h.points, p)
}

// Thin only a full chart. For each time interval keep both endpoints and
// the actual lows and highs of all three curves, including the sum.
func (h *speedHistory) compact() {
	points := h.points
	width := (points[len(points)-1][0] - points[0][0]) / 32
	h.points = h.points[:0]
	for len(points) > 0 {
		end := 1
		for end < len(points) && points[end][0] <= points[0][0]+width {
			end++
		}
		var low, high [3]int
		for i, point := range points[:end] {
			for series, rate := range point.rates() {
				if rate < points[low[series]].rates()[series] {
					low[series] = i
				}
				if rate > points[high[series]].rates()[series] {
					high[series] = i
				}
			}
		}
		keep := []int{0, low[0], high[0], low[1], high[1], low[2], high[2], end - 1}
		slices.Sort(keep)
		for _, i := range slices.Compact(keep) {
			h.points = append(h.points, points[i])
		}
		points = points[end:]
	}
}
