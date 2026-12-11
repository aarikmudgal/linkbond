package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestConcurrentDownloadProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b := &browserDownloads{token: "test", slots: make(chan struct{}, 2)}
	release := make(chan struct{})
	for path := range b.clients {
		b.clients[path] = &http.Client{Transport: rangeTransport(func(r *http.Request) (*http.Response, error) {
			// Hold the last byte so each active transfer has measurable partial progress.
			if path == 1 {
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			w := httptest.NewRecorder()
			w.Header().Set("ETag", `"v1"`)
			http.ServeContent(w, r, "file.txt", time.Time{}, strings.NewReader("abc"))
			resp := w.Result()
			resp.Request = r
			return resp, nil
		})}
	}
	handler := b.handler()
	start := func(id string) <-chan error {
		done := make(chan error, 1)
		b.mu.Lock()
		b.queueFile(id, remoteFile{url: rangeURL, name: id, etag: `"v1"`, size: 3})
		b.mu.Unlock()
		go func() {
			defer func() {
				if p := recover(); p != nil {
					if p != http.ErrAbortHandler {
						panic(p)
					}
					done <- context.Canceled
				}
			}()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", localURL+"/file/"+id, nil))
			switch {
			case w.Code == http.StatusGone:
				done <- context.Canceled // Cancelled before the browser claimed the ticket.
			case w.Body.String() != "abc":
				done <- errors.New("incorrect download contents")
			default:
				done <- nil
			}
		}()
		return done
	}

	request := func(method, path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, localURL+"/api/"+path, nil)
		r.Header.Set("X-Linkbond-Token", b.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s returned %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	waitFor := func(want map[string]string, total [2]int64) {
		t.Helper()
		for {
			w := request("GET", "progress", http.StatusOK)
			var stats sessionProgress
			if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
				t.Fatal(err)
			}
			states := make(map[string]string)
			for _, item := range stats.Transfers {
				states[item.ID] = item.State
				if item.State == "complete" && (item.Bytes != [2]int64{2, 1} || item.Parts != 2 || item.PieceMap != "EM") {
					t.Fatalf("incorrect completed counters: %+v", item)
				}
			}
			if maps.Equal(states, want) && stats.Bytes == total {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("expected %v with totals %v, got %s", want, total, w.Body)
			case <-time.After(time.Millisecond):
			}
		}
	}

	keep, active := start("keep"), start("active")
	states := map[string]string{"keep": "downloading", "active": "downloading"}
	waitFor(states, [2]int64{4, 0})
	next, queued := start("next"), start("queued")
	states["next"], states["queued"] = "queued", "queued"
	waitFor(states, [2]int64{4, 0})

	request("POST", "cancel/queued", http.StatusNoContent)
	states["queued"] = "cancelled"
	waitFor(states, [2]int64{4, 0})
	request("POST", "clear", http.StatusNoContent)
	delete(states, "queued")
	waitFor(states, [2]int64{4, 0})

	request("POST", "cancel/active", http.StatusNoContent)
	states["active"], states["next"] = "cancelled", "downloading"
	waitFor(states, [2]int64{6, 0})
	close(release)
	states["keep"], states["next"] = "complete", "complete"
	waitFor(states, [2]int64{6, 2})
	request("POST", "clear", http.StatusNoContent)
	waitFor(nil, [2]int64{6, 2})

	for _, done := range []<-chan error{queued, active} {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	}
	for _, done := range []<-chan error{keep, next} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPieceMapRetryAndCancellation(t *testing.T) {
	b := &browserDownloads{slots: make(chan struct{}, 1)}
	tr := b.queueFile("test", remoteFile{size: 3*progressPart + 1})
	check := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		b.progress(w, httptest.NewRequest("GET", "/api/progress", nil))
		var s sessionProgress
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if got := s.Transfers[0].PieceMap; got != want {
			t.Fatalf("piece map %q, want %q", got, want)
		}
	}
	check("....")
	b.slots <- struct{}{}
	b.activeSince = time.Now()
	tr.started, tr.State = b.activeSince, "downloading"
	tr.mark(0, 3*progressPart-1, 0, false)
	b.recordPart(tr, 0, 0, progressPart)
	check("Eee.")
	// Reassigning an overlapping range must keep its verified prefix.
	tr.mark(0, 3*progressPart-1, 1, false)
	b.recordPart(tr, progressPart, 1, progressPart)
	tr.mark(3*progressPart, tr.Size-1, 0, false)
	check("EMme")
	b.finishTransfer(tr, context.Canceled, true)
	check("EM..")
}

func TestPieceMapLargeFileSamples(t *testing.T) {
	for _, size := range []int64{8192*progressPart + 1, 32768 * progressPart, math.MaxInt64} {
		b := &browserDownloads{}
		tr := b.queueFile("large", remoteFile{size: size})
		if len(tr.pieces) != 8192 {
			t.Fatalf("unexpected map size %d", len(tr.pieces))
		}
		tr.mark(0, size-1, 1, false)
		for i := range tr.pieces {
			part := int64(2*i+1) * tr.TotalParts / (2 * int64(len(tr.pieces)))
			offset := part * progressPart
			if tr.pieces[i] != 'm' {
				t.Fatalf("sample %d changed before part %d arrived", i, part)
			}
			tr.mark(offset, offset+min(progressPart, size-offset)-1, i%2, true)
			if tr.pieces[i] != "EM"[i%2] {
				t.Fatalf("sample %d missed part %d", i, part)
			}
		}
	}
}
