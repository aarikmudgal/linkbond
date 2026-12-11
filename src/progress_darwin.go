package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

// All changes and snapshots share the browserDownloads lock, including
// updates from parallel workers.
type transferProgress struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Size       int64      `json:"size"`
	State      string     `json:"state"`
	Error      string     `json:"error,omitempty"`
	Bytes      [2]int64   `json:"bytes"`
	Parts      int64      `json:"parts"`
	TotalParts int64      `json:"totalParts"`
	PieceMap   string     `json:"pieceMap"`
	Elapsed    float64    `json:"elapsed"`
	LiveRates  [2]float64 `json:"liveRates"`
	InFlight   [2]int     `json:"inFlight"`
	pieces     []byte
	block      int64
	history    speedHistory
	started    time.Time
	ticket     *remoteFile // retained only until Safari claims the one-use URL
	cancel     context.CancelFunc
}

// queueFile, findTransfer and finishTransfer are called with b.mu held.
func (b *browserDownloads) queueFile(id string, f remoteFile) *transferProgress {
	t := &transferProgress{ID: id, Name: f.name, Size: f.size, State: "queued", ticket: &f}
	chunk, count := rangeLayout(f.size)
	t.TotalParts = count
	t.block = min(int64(progressPart), chunk)
	t.pieces = bytes.Repeat([]byte{'.'}, int(min(count, 8192)))
	b.transfers = append(b.transfers, t)
	return t
}

// mark updates the sampled parts of an inclusive byte range under b.mu.
// Cell i represents part floor((i + 0.5) * TotalParts / len(pieces)).
func (t *transferProgress) mark(start, end int64, path int, done bool) {
	if len(t.pieces) == 0 {
		return
	}
	first, limit := start/t.block, end/t.block+1
	cells := int64(len(t.pieces))
	if cells < t.TotalParts {
		// Count sample centers strictly before either boundary. Multiplying
		// part indexes (at most 2^42), instead of byte offsets, fits in int64.
		bias := (t.TotalParts - 1) / 2
		first = (first*cells + bias) / t.TotalParts
		limit = (limit*cells + bias) / t.TotalParts
	}
	code := "em"[path]
	if done {
		code = "EM"[path]
	}
	for i := first; i < limit; i++ {
		if t.pieces[i] != 'E' && t.pieces[i] != 'M' {
			t.pieces[i] = code
		}
	}
}

func (b *browserDownloads) findTransfer(id string) *transferProgress {
	for _, t := range b.transfers {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (b *browserDownloads) expireTicket(t *transferProgress) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.ticket == nil {
		return
	}
	// Safari may hold additional requests in its own connection queue.
	if len(b.slots) == cap(b.slots) {
		time.AfterFunc(90*time.Second, func() { b.expireTicket(t) })
		return
	}
	b.finishTransfer(t, errors.New("The browser did not start the download. Allow downloads for this page and try again."), false)
}

func (b *browserDownloads) recordPart(t *transferProgress, start int64, path, size int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	t.history.record(now.Sub(t.started), t.Bytes)
	b.history.record(b.elapsed+now.Sub(b.activeSince), b.bytes)
	t.mark(start, start+int64(size)-1, path, true)
	t.Bytes[path] += int64(size)
	b.bytes[path] += int64(size)
	t.Parts++
}

func (b *browserDownloads) finishTransfer(t *transferProgress, err error, cancelled bool) {
	if !t.started.IsZero() {
		now := time.Now()
		elapsed := now.Sub(t.started)
		t.Elapsed = elapsed.Seconds()
		t.history.finish(elapsed, t.Bytes)
		t.history.recent = nil
		<-b.slots
		if len(b.slots) == 0 {
			b.elapsed += now.Sub(b.activeSince)
			b.activeSince = time.Time{}
			b.history.finish(b.elapsed, b.bytes)
		}
	}
	t.ticket = nil
	t.cancel = nil
	for i, code := range t.pieces {
		if code == 'e' || code == 'm' {
			t.pieces[i] = '.'
		}
	}
	t.PieceMap = string(t.pieces)
	t.pieces = nil
	switch {
	case err == nil:
		t.State = "complete"
	case cancelled:
		t.State = "cancelled"
	default:
		t.State = "failed"
		t.Error = err.Error()
	}
	// Keep active entries and a bounded, newest-first history by completion.
	index := slices.Index(b.transfers, t)
	b.transfers = append(slices.Delete(b.transfers, index, index+1), t)
	finished := 0
	for i, item := range slices.Backward(b.transfers) {
		if item.finished() {
			finished++
			if finished > 20 {
				b.transfers = slices.Delete(b.transfers, i, i+1)
				break
			}
		}
	}
}

func (t *transferProgress) finished() bool {
	return t.cancel == nil && t.ticket == nil
}

type sessionProgress struct {
	Transfers []transferProgress `json:"transfers"`
	Bytes     [2]int64           `json:"bytes"`
	Elapsed   float64            `json:"elapsed"`
	LiveRates [2]float64         `json:"liveRates"`
	Chart     speedChart         `json:"chart"`
}

func (b *browserDownloads) progress(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("chart")
	b.mu.Lock()
	now := time.Now()
	stats := sessionProgress{Bytes: b.bytes, Elapsed: b.elapsed.Seconds(), Transfers: make([]transferProgress, 0, len(b.transfers))}
	if !b.activeSince.IsZero() {
		elapsed := b.elapsed + now.Sub(b.activeSince)
		stats.Elapsed = elapsed.Seconds()
		stats.LiveRates = b.history.live(elapsed, b.bytes)
	}
	selected := &b.history
	for _, t := range slices.Backward(b.transfers) {
		item := *t
		item.history = speedHistory{}
		if t.pieces != nil {
			item.PieceMap = string(t.pieces)
			item.pieces = nil
		}
		if item.State == "downloading" {
			elapsed := now.Sub(item.started)
			item.Elapsed = elapsed.Seconds()
			item.LiveRates = t.history.live(elapsed, item.Bytes)
		}
		if id != "" && t.ID == id {
			selected = &t.history
			stats.Chart.ID = id
		}
		stats.Transfers = append(stats.Transfers, item)
	}
	// The encoder runs outside the lock. Only copy the chart on display.
	stats.Chart.Points = append([]speedPoint{}, selected.points...)
	b.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

func (b *browserDownloads) cancelTransfer(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	t := b.findTransfer(r.PathValue("id"))
	if t != nil && t.ticket != nil {
		b.finishTransfer(t, context.Canceled, true)
	} else if t != nil && t.cancel != nil {
		t.cancel()
	}
	b.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (b *browserDownloads) clearFinished(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.transfers = slices.DeleteFunc(b.transfers, (*transferProgress).finished)
	b.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}
