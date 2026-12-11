package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"time"
)

func publicAddress(destination string) bool {
	addr, err := netip.ParseAddrPort(destination)
	if err != nil || !addr.Addr().Is4() {
		return false
	}
	ip := addr.Addr()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	octets := ip.As4()
	return octets[0] != 0 && octets[0] < 224 &&
		!(octets[0] == 100 && octets[1] >= 64 && octets[1] <= 127)
}

func directURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func downloadClient(device string) *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, previous []*http.Request) error {
			if len(previous) >= 8 || !directURL(req.URL) ||
				req.Header.Get("If-Match") != "" || req.Header.Get("If-Unmodified-Since") != "" {
				return errors.New("unsupported redirect")
			}
			req.Header.Del("Referer")
			return nil
		},
		// Separate pools prevent connection reuse on the wrong interface.
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
				return dialInterface(ctx, device, address, true)
			},
			DisableCompression:  true,
			IdleConnTimeout:     30 * time.Second,
			MaxIdleConnsPerHost: ethernetWorkers,
			MaxIdleConns:        12,
			TLSHandshakeTimeout: 8 * time.Second,
		},
	}
}

const (
	progressPart         = 2 << 20
	ethernetWorkers      = 8
	initialMobileWorkers = 2
	partTimeout          = 30 * time.Second
)

type downloadRange struct {
	start, end int64
	data       bytes.Buffer
	path       int
	counted    int
	browser    *browserDownloads
	transfer   *transferProgress
	timer      *time.Timer
}

// readRange validates the file version and offsets before its first write.
// Count full parts as they arrive, holding the final part until the response
// length is verified. Safari only receives fully checked ranges.
func (p *downloadRange) Write(data []byte) (int, error) {
	n, err := p.data.Write(data)
	for p.data.Len()-p.counted >= progressPart && p.counted+progressPart < int(p.end-p.start+1) {
		p.counted += progressPart
		p.timer.Reset(partTimeout)
		p.browser.recordPart(p.transfer, p.start+int64(p.counted-progressPart), p.path, progressPart)
	}
	return n, err
}

// Apply the timeout per progress part, so a slow but healthy link can finish
// a large request. A stalled request can resume on the other interface.
func (p *downloadRange) fetch(ctx context.Context, f remoteFile, initialTimeout time.Duration) error {
	p.browser.mu.Lock()
	p.transfer.mark(p.start+int64(p.counted), p.end, p.path, false)
	p.transfer.InFlight[p.path]++
	p.browser.mu.Unlock()
	defer func() {
		p.browser.mu.Lock()
		p.transfer.InFlight[p.path]--
		p.browser.mu.Unlock()
	}()
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p.timer = time.AfterFunc(initialTimeout, func() { cancel(context.DeadlineExceeded) })
	defer p.timer.Stop()
	err := f.fetch(attempt, p.browser.clients[p.path], p.start+int64(p.counted), p.end, p)
	if err != nil && context.Cause(attempt) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return err
}

func (p *downloadRange) fill(ctx context.Context, f remoteFile, path int) error {
	p.path = path
	p.counted = 0
	size := int(p.end - p.start + 1)
	if p.data.Cap() < size {
		// A slot can move from a small mobile range to a full wired
		// range. Avoid growing its capacity past the window budget.
		p.data = *bytes.NewBuffer(make([]byte, 0, size))
	} else {
		p.data.Reset()
	}
	// Move a request that hasn't supplied its first part to the other
	// link sooner. Allow the full timeout between parts and on retries.
	err := p.fetch(ctx, f, 12*time.Second)
	var networkErr net.Error
	if ctx.Err() == nil && (errors.As(err, &networkErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		// Resume a short read over the other link from the last complete part.
		// The replacement response must still match the original file version.
		p.path = 1 - path
		p.data.Truncate(p.counted)
		err = p.fetch(ctx, f, partTimeout)
	}
	if err == nil {
		p.browser.recordPart(p.transfer, p.start+int64(p.counted), p.path, p.data.Len()-p.counted)
	}
	return err
}

// Large requests amortize server response time. Keep small files split across
// both links and preserve the dashboard's finer-grained progress counters.
func rangeLayout(size int64) (chunk, totalParts int64) {
	block := min(int64(progressPart), size/2+size%2)
	totalParts = (size-1)/block + 1
	if size < 48<<20 {
		return block, totalParts
	}
	blocksPerRequest := min(int64(16), (totalParts-1)/(ethernetWorkers+initialMobileWorkers)+1)
	return block * blocksPerRequest, totalParts
}

// Keep a full set of Ethernet requests available. Mobile adds parallelism
// according to observed throughput per request, including server wait time.
type downloadSchedule struct {
	active [2]int
	rate   [2]float64
	budget *mobileBudget
}

// On a large file, learn the useful Ethernet rate from the file itself.
// Measure on a clock so slow requests are reflected even before they finish.
type mobileBudget struct {
	limit int
	wired float64
	below int
	last  time.Time
	bytes [2]int64
}

func (m *mobileBudget) update(now time.Time, received [2]int64, mobileActive int) {
	seconds := now.Sub(m.last).Seconds()
	wired := float64(received[0]-m.bytes[0]) / seconds
	mobile := float64(received[1]-m.bytes[1]) / seconds
	m.last, m.bytes = now, received
	if m.limit == 0 {
		// Let existing mobile requests drain before taking a fresh baseline.
		if mobileActive == 0 && mobile == 0 {
			m.wired, m.limit = wired, initialMobileWorkers
		}
		return
	}
	if wired+mobile >= m.wired {
		m.below = 0
		m.limit = min(3, m.limit+1)
		// Ethernet can recover from a slow start. Follow sustained increases
		// gradually, without treating one burst as the new baseline.
		m.wired += 0.25 * max(0, wired-m.wired)
		return
	}
	// Two slow windows prevent an isolated delay from disabling 5G.
	m.below++
	if m.below >= 2 {
		m.below = 0
		if m.limit > 1 {
			m.limit = 1
		} else {
			m.limit = 0
		}
	}
}

func (s *downloadSchedule) next(chunk int64) (path int, size int64, available bool) {
	mobile := initialMobileWorkers
	mobileSize := chunk
	if s.rate[0] > 0 && s.rate[1] > 0 {
		ratio := s.rate[1] / s.rate[0]
		mobile = int(min(3, max(1, 1.5*ratio+0.5)))
		// Keep a slow mobile request from holding up many faster Ethernet
		// ranges. Preserve part boundaries for retries and progress accounting.
		if ratio < 0.5 && chunk > progressPart {
			blocks := max(1, int64(float64(chunk/progressPart)*ratio+0.5))
			mobileSize = blocks * progressPart
		}
	}
	if s.budget != nil {
		mobile = min(mobile, s.budget.limit)
	}
	// Start one mobile request alongside the first Ethernet request.
	// After that, refill Ethernet vacancies before adding mobile work.
	if s.active[0] < ethernetWorkers && (mobile == 0 || s.active[0] == 0 || s.active[1] > 0 || s.rate[1] > 0) {
		return 0, chunk, true
	}
	if s.active[1] < mobile {
		return 1, mobileSize, true
	}
	return 0, 0, false
}

func (s *downloadSchedule) completed(path int, size int, elapsed time.Duration) {
	s.active[path]--
	rate := float64(size) / elapsed.Seconds()
	if s.rate[path] == 0 {
		s.rate[path] = rate
	} else {
		s.rate[path] += 0.25 * (rate - s.rate[path])
	}
}

type rangeResult struct {
	piece   *downloadRange
	path    int
	elapsed time.Duration
	err     error
}

// Normally completed ranges go straight to Safari. If an early range lags,
// recycle a buffer by moving a later, verified range to private scratch space.
// Cap disk use at 32 ranges and fall back to waiting if space is unavailable.
type reorderQueue struct {
	free    []*downloadRange
	ready   map[int64]*downloadRange
	spill   *os.File
	noSpill bool
	slots   [32]struct{ start, length int64 }
	chunk   int64
	written int64
}

func (q *reorderQueue) take() *downloadRange {
	if n := len(q.free); n > 0 {
		p := q.free[n-1]
		q.free = q.free[:n-1]
		return p
	}
	if q.noSpill || len(q.ready) == 0 {
		return nil
	}
	if q.spill == nil {
		file, err := os.CreateTemp("", "linkbond-*")
		if err != nil {
			q.noSpill = true
			return nil
		}
		// Unlink before writing. Closing the last descriptor (even on
		// process exit) frees the space without leaving any file behind.
		if os.Remove(file.Name()) != nil {
			file.Close()
			q.noSpill = true
			return nil
		}
		q.spill = file
	}
	for i := range q.slots {
		if q.slots[i].length != 0 {
			continue
		}
		// Keep the closest ranges in RAM for the next ordered write.
		var last int64
		for start := range q.ready {
			last = max(last, start)
		}
		p := q.ready[last]
		n, err := q.spill.WriteAt(p.data.Bytes(), int64(i)*q.chunk)
		if err != nil {
			q.noSpill = true
			return nil
		}
		q.slots[i].start, q.slots[i].length = last, int64(n)
		delete(q.ready, last)
		return p
	}
	return nil
}

func (q *reorderQueue) flush(dst io.Writer) error {
next:
	for {
		if p := q.ready[q.written]; p != nil {
			n, err := p.data.WriteTo(dst)
			if err != nil {
				return err
			}
			delete(q.ready, q.written)
			q.free = append(q.free, p)
			q.written += n
			continue
		}
		for i, slot := range q.slots {
			if slot.length == 0 || slot.start != q.written {
				continue
			}
			r := io.NewSectionReader(q.spill, int64(i)*q.chunk, slot.length)
			if _, err := io.CopyN(dst, r, slot.length); err != nil {
				return err
			}
			q.slots[i].length = 0
			q.written += slot.length
			continue next
		}
		return nil
	}
}

// Each worker owns its buffer until it publishes a verified result.
func (b *browserDownloads) streamDownload(parent context.Context, dst io.Writer, f remoteFile, transfer *transferProgress) error {
	ctx, cancel := context.WithCancel(parent)
	chunk, totalParts := rangeLayout(f.size)
	var group sync.WaitGroup
	defer func() {
		cancel()
		group.Wait()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case b.slots <- struct{}{}:
		b.mu.Lock()
		transfer.State = "downloading"
		transfer.TotalParts = totalParts
		transfer.started = time.Now()
		if b.activeSince.IsZero() {
			b.activeSince = transfer.started
		}
		b.mu.Unlock()
	}
	// Bound reordering memory while allowing fast workers to fetch ahead.
	window := int(min(16, (384<<20)/chunk, totalParts))
	queue := reorderQueue{chunk: chunk, ready: make(map[int64]*downloadRange)}
	for range window {
		queue.free = append(queue.free, &downloadRange{browser: b, transfer: transfer})
	}
	defer func() {
		if queue.spill != nil {
			queue.spill.Close()
		}
	}()
	results := make(chan rangeResult, window)
	var schedule downloadSchedule
	var tick <-chan time.Time
	if f.size >= 512<<20 {
		schedule.budget = &mobileBudget{last: transfer.started}
		ticker := time.NewTicker(rateWindow)
		defer ticker.Stop()
		tick = ticker.C
	}
	picker := newRangePicker(f.size, chunk)
	for queue.written < f.size {
		for picker.left > 0 {
			path, length, ok := schedule.next(chunk)
			if !ok {
				break
			}
			p := queue.take()
			if p == nil {
				break
			}
			// Break up the last few requests so a slow path owns less
			// unfinished data while the other path runs out of work.
			if f.size >= 512<<20 && picker.left <= 128<<20 {
				length = min(length, 8<<20)
			}
			p.start, p.end = picker.take(path, length, queue.written)
			schedule.active[path]++
			group.Add(1)
			go func() {
				defer group.Done()
				start := time.Now()
				err := p.fill(ctx, f, path)
				results <- rangeResult{p, path, time.Since(start), err}
			}()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			b.mu.Lock()
			schedule.budget.update(time.Now(), transfer.Bytes, schedule.active[1])
			b.mu.Unlock()
			continue
		case result := <-results:
			p := result.piece
			if result.err != nil {
				return fmt.Errorf("%s: %w", b.devices[p.path], result.err)
			}
			queue.ready[p.start] = p
			schedule.completed(result.path, p.data.Len(), result.elapsed)
		}
		if err := queue.flush(dst); err != nil {
			return err
		}
	}
	return nil
}
