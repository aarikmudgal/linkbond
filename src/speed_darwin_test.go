package main

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestBackgroundSpeedSamples(t *testing.T) {
	var h speedHistory
	var bytes [2]int64
	h.record(250*time.Millisecond, bytes)
	bytes[0] = 375000
	h.record(2250*time.Millisecond, bytes)
	bytes[1] = 750000
	if len(h.points) != 0 {
		t.Fatal("sampled before the first window was complete")
	}
	h.record(7*time.Second, bytes)
	bytes[0] += 1125000
	h.finish(7250*time.Millisecond, bytes)
	want := []speedPoint{{3, 1, 2}, {4, 0, 2}, {5, 0, 2}, {6, 0, 0}, {7, 0, 0}, {7.25, 3, 0}}
	if !slices.Equal(h.points, want) {
		t.Fatalf("without polling got %v, want %v", h.points, want)
	}
}

func TestSpeedHistoryKeepsExtrema(t *testing.T) {
	// The fastest combined sample differs from either link's peak.
	extrema := []speedPoint{{4, 10, 4}, {5, 4, 10}, {6, 8, 8}, {7, 1, 4}, {8, 4, 1}, {9, 2, 2}}
	h := speedHistory{points: append([]speedPoint{{3, 5, 5}}, extrema...)}
	for second := 10; second <= 5000; second++ {
		at := time.Duration(second) * time.Second
		h.recent = []byteMark{{at: at}}
		h.sample(at, [2]int64{1875000, 1875000}) // 5 Mbit/s per link
		if len(h.points) > maxPoints {
			t.Fatal("chart exceeded its bound")
		}
	}
	if h.points[0][0] != 3 || h.points[len(h.points)-1][0] != 5000 {
		t.Fatal("lost an endpoint")
	}
	for _, point := range extrema {
		if !slices.Contains(h.points, point) {
			t.Fatalf("lost extremum %v", point)
		}
	}
	for i := 1; i < len(h.points); i++ {
		if h.points[i-1][0] >= h.points[i][0] {
			t.Fatal("chart timestamps out of order")
		}
	}
}

func TestSpeedChartSelection(t *testing.T) {
	b := &browserDownloads{slots: make(chan struct{}, 1)}
	b.slots <- struct{}{}
	b.activeSince = time.Now().Add(-time.Second)
	tr := &transferProgress{ID: "first", State: "downloading", started: b.activeSince}
	b.transfers = []*transferProgress{tr}
	b.recordPart(tr, 0, 0, 125000)
	b.recordPart(tr, 125000, 1, 250000)
	read := func(id string) sessionProgress {
		t.Helper()
		w := httptest.NewRecorder()
		b.progress(w, httptest.NewRequest("GET", "/api/progress?chart="+id, nil))
		var s sessionProgress
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := read(tr.ID)
	if s.Chart.ID != tr.ID || s.Chart.Points == nil || s.LiveRates[0] <= 0 || s.LiveRates != s.Transfers[0].LiveRates {
		t.Fatalf("invalid active chart or live rates: %+v", s)
	}
	b.finishTransfer(tr, nil, false)
	s = read(tr.ID)
	if len(s.Chart.Points) != 1 || s.Chart.Points[0] != (speedPoint{s.Elapsed, 1 / s.Elapsed, 2 / s.Elapsed}) {
		t.Fatalf("incorrect short file average: %v", s.Chart.Points)
	}
	if s.LiveRates != [2]float64{} || s.Transfers[0].LiveRates != [2]float64{} {
		t.Fatal("inactive download still reporting live traffic")
	}
	b.clearFinished(httptest.NewRecorder(), nil)
	for _, id := range []string{"", tr.ID} {
		after := read(id)
		if after.Chart.ID != "" || after.Elapsed != s.Elapsed || !slices.Equal(after.Chart.Points, s.Chart.Points) {
			t.Fatal("idle session history changed after clearing files")
		}
	}
}
