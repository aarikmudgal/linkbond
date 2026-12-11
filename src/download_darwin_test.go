package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type completedRange struct {
	io.Reader
	notify func()
}

func (r completedRange) Close() error {
	r.notify()
	return nil
}

func TestDownloadScheduleAdaptsWhileRunning(t *testing.T) {
	const chunk = 16 * progressPart
	var schedule downloadSchedule
	refill := func(mobile int, mobileSize int64) {
		t.Helper()
		want := [2]int{8, mobile}
		for schedule.active != want {
			path, size, ok := schedule.next(chunk)
			if !ok || schedule.active[path] >= want[path] {
				t.Fatalf("cannot fill %v slots from %v, selected %d", want, schedule.active, path)
			}
			if path == 1 && schedule.active[0] < want[0] {
				t.Fatalf("assigned more mobile work with Ethernet slots available: %v", schedule.active)
			}
			if size != [2]int64{chunk, mobileSize}[path] {
				t.Fatalf("wrong size %d for path %d at rates %v", size, path, schedule.rate)
			}
			schedule.active[path]++
		}
		if _, _, ok := schedule.next(chunk); ok {
			t.Fatalf("scheduled past capacity %v", want)
		}
	}
	// Even a two-range file should start on both links.
	for first := range 2 {
		path, size, ok := schedule.next(chunk)
		if !ok || path != first || size != chunk {
			t.Fatalf("initial range %d got path %d and size %d", first, path, size)
		}
		schedule.active[path]++
	}
	refill(2, chunk)

	// Slower mobile drops to a single, shorter request. Existing requests drain.
	schedule.completed(0, chunk, time.Second)
	schedule.completed(1, chunk, 8*time.Second)
	refill(1, chunk/8)
	schedule.completed(1, chunk, 8*time.Second)
	refill(1, chunk/8)

	// A faster mobile link recovers full-length requests and extra concurrency.
	schedule.completed(1, chunk/8, 10*time.Millisecond)
	refill(3, chunk)

	// Ethernet speeds up while all three mobile slots are still occupied.
	schedule.completed(0, chunk, time.Millisecond)
	refill(3, chunk)
	for left := 2; left > 0; left-- {
		schedule.completed(1, chunk, time.Second)
		refill(left, chunk)
	}
	schedule.completed(1, chunk, time.Second)
	refill(1, progressPart)
}

func TestReorderQueueSpillsAcrossGap(t *testing.T) {
	q := reorderQueue{chunk: 2, ready: map[int64]*downloadRange{
		2: {start: 2, end: 3, data: *bytes.NewBufferString("cd")},
		4: {start: 4, end: 4, data: *bytes.NewBufferString("e")},
	}}
	tail, first := q.take(), q.take()
	if q.spill == nil {
		t.Fatal("missing scratch file")
	}
	defer q.spill.Close()
	if _, err := os.Stat(q.spill.Name()); !os.IsNotExist(err) {
		t.Fatalf("scratch file should already be unlinked, got %v", err)
	}
	if tail == nil || first == nil || tail == first {
		t.Fatal("failed to recycle both buffers")
	}
	tail.start, tail.end = 5, 6
	tail.data.Reset()
	tail.data.WriteString("fg")
	q.ready[5] = tail
	var dst strings.Builder
	if err := q.flush(&dst); err != nil || dst.Len() != 0 {
		t.Fatalf("wrote past a gap: %q, %v", dst.String(), err)
	}
	first.start, first.end = 0, 1
	first.data.Reset()
	first.data.WriteString("ab")
	q.ready[0] = first
	if err := q.flush(&dst); err != nil || dst.String() != "abcdefg" || q.written != 7 {
		t.Fatalf("incorrect reassembly: %q, %v", dst.String(), err)
	}
	for _, slot := range q.slots {
		if slot.length != 0 {
			t.Fatal("scratch slot was not released")
		}
	}
}

func TestReorderQueueDisablesSpillOnWriteError(t *testing.T) {
	// A read-only descriptor rejects writes even when the test runs as root.
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	q := reorderQueue{spill: file, chunk: 1, ready: map[int64]*downloadRange{
		1: {start: 1, end: 1, data: *bytes.NewBufferString("b")},
	}}
	if q.take() != nil || !q.noSpill {
		t.Fatal("expected to stop spilling and wait for the missing range")
	}
	q.ready[0] = &downloadRange{data: *bytes.NewBufferString("a")}
	var dst strings.Builder
	if err := q.flush(&dst); err != nil || dst.String() != "ab" || q.take() == nil {
		t.Fatalf("failed to recover in memory: %q, %v", dst.String(), err)
	}
}

func TestStreamDownloadReordersAcrossWindow(t *testing.T) {
	// Cross the 16-piece window and finish with a short piece.
	data := make([]byte, 34<<20+137)
	for i := range data {
		data[i] = byte(i ^ (i >> 20))
	}
	f := remoteFile{url: rangeURL, size: int64(len(data)), etag: `"v1"`}
	var clients [2]*http.Client
	tailRead := make(chan struct{})
	for path := range clients {
		clients[path] = &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
			var start, end int64
			if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
				return nil, err
			}
			// The tail is outside the memory window. Reaching it while the
			// first range stalls requires recycling buffers through scratch.
			if start == 0 {
				select {
				case <-tailRead:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			r := rangeResponse(req)
			r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, f.size))
			r.ContentLength = end - start + 1
			r.Body = io.NopCloser(bytes.NewReader(data[start : end+1]))
			if end == f.size-1 {
				r.Body = completedRange{r.Body, func() { close(tailRead) }}
			}
			return r, nil
		})}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := sha256.New()
	b := &browserDownloads{token: "test", devices: [2]string{"ethernet", "usb"}, clients: clients, slots: make(chan struct{}, 4)}
	transfer := b.queueFile("transfer", f)
	if err := b.streamDownload(ctx, got, f, transfer); err != nil {
		t.Fatal(err)
	}
	b.finishTransfer(transfer, nil, false)
	want := sha256.Sum256(data)
	if !bytes.Equal(got.Sum(nil), want[:]) {
		t.Fatal("reassembled download differs from original")
	}
	req := httptest.NewRequest("GET", localURL+"/api/progress", nil)
	req.Header.Set("X-Linkbond-Token", b.token)
	w := httptest.NewRecorder()
	b.handler().ServeHTTP(w, req)
	var stats sessionProgress
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil || len(stats.Transfers) != 1 {
		t.Fatalf("expected one transfer: %s", w.Body.String())
	}
	info := stats.Transfers[0]
	if info.State != "complete" || info.Parts != info.TotalParts || info.Elapsed <= 0 ||
		info.Bytes[0] == 0 || info.Bytes[1] == 0 || info.Bytes[0]+info.Bytes[1] != f.size || stats.Bytes != info.Bytes {
		t.Fatalf("incorrect transfer summary: %+v", info)
	}
}

func TestStreamDownloadRetriesOnlyUnfinishedParts(t *testing.T) {
	const partSize = 2 << 20
	const resume = 2 * partSize
	data := make([]byte, 50<<20+137)
	// Distinguish each full part and the short tail in the digest.
	for i := 0; i < len(data); i += partSize {
		data[i] = byte(i/partSize + 1)
	}
	f := remoteFile{url: rangeURL, size: int64(len(data)), etag: `"v1"`}
	b := &browserDownloads{slots: make(chan struct{}, 4)}
	transfer := b.queueFile("retry", f)
	var mu sync.Mutex
	var wantBytes [2]int64
	var firstEnd int64
	var firstPath, retries int
	tailRead := make(chan struct{})
	for path := range b.clients {
		b.clients[path] = &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
			var start, end int64
			if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
				return nil, err
			}
			r := rangeResponse(req)
			r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, f.size))
			r.ContentLength = end - start + 1
			// Force the short tail to complete before the first full range.
			if start == 0 {
				select {
				case <-tailRead:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if start == 0 {
				if firstEnd != 0 || end < resume+137 {
					return nil, fmt.Errorf("expected one grouped request at byte zero, got 0-%d", end)
				}
				firstEnd, firstPath = end, path
				// Truncate after two complete parts and some invalid bytes.
				// The other link must replace the entire incomplete part.
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data[:resume]),
					bytes.NewReader(bytes.Repeat([]byte{0xff}, 137))))
				wantBytes[path] += resume
				return r, nil
			}
			if start == resume {
				retries++
				if end != firstEnd || path == firstPath {
					return nil, fmt.Errorf("unexpected retry %d-%d on path %d", start, end, path)
				}
			}
			wantBytes[path] += r.ContentLength
			r.Body = io.NopCloser(bytes.NewReader(data[start : end+1]))
			if end == f.size-1 {
				r.Body = completedRange{r.Body, func() { close(tailRead) }}
			}
			return r, nil
		})}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := sha256.New()
	if err := b.streamDownload(ctx, got, f, transfer); err != nil {
		t.Fatal(err)
	}
	b.finishTransfer(transfer, nil, false)
	want := sha256.Sum256(data)
	if !bytes.Equal(got.Sum(nil), want[:]) {
		t.Fatal("retried download differs from original")
	}
	if retries != 1 || wantBytes[0]+wantBytes[1] != f.size {
		t.Fatalf("unexpected requests: %d retries, verified bytes %v", retries, wantBytes)
	}
	wantParts := (f.size + partSize - 1) / partSize
	if transfer.Parts != wantParts || transfer.TotalParts != wantParts ||
		transfer.Bytes != wantBytes || b.bytes != wantBytes {
		t.Fatalf("expected %d parts and %v bytes, got %+v, session bytes %v", wantParts, wantBytes, transfer, b.bytes)
	}
}

func TestBrowserRejectsUntrustedRequests(t *testing.T) {
	const token = "session-token"
	handler := (&browserDownloads{token: token}).handler()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", localURL+"/", nil))
	if w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("Safari needs the local origin on form submissions")
	}
	for _, tc := range []struct{ name, method, target, origin, key string }{
		{"host", "GET", "http://evil.example/api/session", "", ""},
		{"origin", "POST", localURL + "/api/prepare", "https://evil.example", token},
		{"opaque origin", "POST", localURL + "/api/prepare", "null", token},
		{"progress token", "GET", localURL + "/api/progress", localURL, ""},
		{"extension progress", "GET", localURL + "/api/progress", "safari-web-extension://test", token},
		{"Chrome extension progress", "GET", localURL + "/api/progress", "chrome-extension://abcdefghijklmnopabcdefghijklmnop", token},
		{"Chrome extension missing token", "POST", localURL + "/api/prepare", "chrome-extension://abcdefghijklmnopabcdefghijklmnop", ""},
		{"token", "POST", localURL + "/api/prepare", localURL, "wrong"},
		{"missing token", "POST", localURL + "/api/prepare", localURL, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{"url":"`+rangeURL+`"}`))
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("X-Linkbond-Token", tc.key)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), token) {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestBrowserExtensionOrigins(t *testing.T) {
	const token = "session-token"
	handler := (&browserDownloads{token: token}).handler()
	for name, origin := range map[string]string{
		"Safari": "safari-web-extension://test",
		"Chrome": "chrome-extension://abcdefghijklmnopabcdefghijklmnop",
	} {
		t.Run(name, func(t *testing.T) {
			session := httptest.NewRequest("GET", localURL+"/api/session", nil)
			session.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, session)
			if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != origin || !strings.Contains(w.Body.String(), token) {
				t.Fatalf("session response: %d %v %s", w.Code, w.Header(), w.Body)
			}

			preflight := httptest.NewRequest("OPTIONS", localURL+"/api/prepare", nil)
			preflight.Header.Set("Origin", origin)
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, preflight)
			if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != origin {
				t.Fatalf("preflight response: %d %v", w.Code, w.Header())
			}

			prepare := httptest.NewRequest("POST", localURL+"/api/prepare", strings.NewReader(`{"url":"http://example.com/file.zip"}`))
			prepare.Header.Set("Origin", origin)
			prepare.Header.Set("X-Linkbond-Token", token)
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, prepare)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected URL validation after origin and token checks, got %d %s", w.Code, w.Body)
			}
		})
	}
}
