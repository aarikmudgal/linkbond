package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mtu    = 1400
	header = 10 // global sequence number and payload length, both big endian
	stall  = 8 * time.Second
)

type packet struct {
	data [header + mtu]byte
	size int
}

var pool = sync.Pool{New: func() any { return new(packet) }}

type lane struct {
	conn       net.Conn
	name       string
	send, recv chan *packet
	tx, rx     atomic.Uint64
}

type pair [2]*lane

func newLane(c net.Conn, name string) *lane {
	return &lane{conn: c, name: name, send: make(chan *packet, 64), recv: make(chan *packet, 4096)}
}

// Stripe even one flow. If one TCP writer backs up, use the writable link.
func (p pair) distribute(ctx context.Context, src io.Reader) error {
	prefer := 0
	for seq := uint64(0); ; seq++ {
		frame := pool.Get().(*packet)
		n, err := src.Read(frame.data[header:])
		if err != nil {
			return err
		}
		if n <= 0 || n > mtu {
			return fmt.Errorf("invalid packet length %d", n)
		}
		frame.size = n
		binary.BigEndian.PutUint64(frame.data[:8], seq)
		binary.BigEndian.PutUint16(frame.data[8:header], uint16(n))
		select {
		case p[prefer].send <- frame:
			prefer = 1 - prefer
		default:
			select {
			case p[0].send <- frame:
				prefer = 1
			case p[1].send <- frame:
				prefer = 0
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (l *lane) write(ctx context.Context) error {
	beat := time.NewTicker(time.Second)
	defer beat.Stop()
	buf := make([]byte, 0, 16<<10)
	for {
		buf = buf[:0]
		count := 0
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-beat.C:
			buf = append(buf, make([]byte, header)...)
		case frame := <-l.send:
			// Coalesce already queued packets into a TLS record without a batching timer.
			for {
				buf = append(buf, frame.data[:header+frame.size]...)
				count += frame.size
				pool.Put(frame)
				if len(l.send) == 0 || cap(buf)-len(buf) < header+mtu {
					break
				}
				frame = <-l.send
			}
		}
		l.conn.SetWriteDeadline(time.Now().Add(stall))
		if _, err := l.conn.Write(buf); err != nil {
			return fmt.Errorf("%s write: %w", l.name, err)
		}
		l.tx.Add(uint64(count))
	}
}

func (l *lane) read(ctx context.Context) error {
	r := bufio.NewReaderSize(l.conn, 16<<10)
	var refresh time.Time
	for {
		now := time.Now()
		if now.After(refresh) {
			l.conn.SetReadDeadline(now.Add(stall))
			refresh = now.Add(time.Second)
		}
		frame := pool.Get().(*packet)
		if _, err := io.ReadFull(r, frame.data[:header]); err != nil {
			return fmt.Errorf("%s read: %w", l.name, err)
		}
		n := int(binary.BigEndian.Uint16(frame.data[8:header]))
		if n == 0 {
			pool.Put(frame)
			continue
		}
		if n > mtu {
			return fmt.Errorf("oversized packet from %s", l.name)
		}
		if _, err := io.ReadFull(r, frame.data[header:header+n]); err != nil {
			return err
		}
		frame.size = n
		select {
		case l.recv <- frame:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// TCP keeps each lane ordered. Hold its first early packet until the other lane
// fills the gap. Bounded receive queues absorb different network delays.
func (p pair) merge(ctx context.Context, dst io.Writer) error {
	input := [2]chan *packet{p[0].recv, p[1].recv}
	var early *packet
	var held int
	for seq := uint64(0); ; {
		var frame *packet
		var i int
		if early != nil && binary.BigEndian.Uint64(early.data[:8]) == seq {
			frame, i = early, held
			input[i] = p[i].recv
			early = nil
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case frame = <-input[0]:
				i = 0
			case frame = <-input[1]:
				i = 1
			}
			got := binary.BigEndian.Uint64(frame.data[:8])
			if got != seq {
				if early != nil || got < seq {
					return errors.New("invalid packet sequence")
				}
				early, held = frame, i
				input[i] = nil
				continue
			}
		}
		n, err := dst.Write(frame.data[header : header+frame.size])
		p[i].rx.Add(uint64(n))
		if err != nil {
			return err
		}
		if n != frame.size {
			return io.ErrShortWrite
		}
		pool.Put(frame)
		seq++
	}
}

func (p pair) report(start time.Time, previous *[2][2]uint64) {
	elapsed := time.Since(start).Seconds()
	var rates [2][2]float64
	for i, l := range p {
		for j, count := range [2]uint64{l.rx.Load(), l.tx.Load()} {
			rates[i][j] = float64(count-previous[i][j]) * 8 / 1e6 / elapsed
			previous[i][j] = count
		}
	}
	log.Printf("Mbit/s down/up   %s %.1f/%.1f   %s %.1f/%.1f   total %.1f/%.1f",
		p[0].name, rates[0][0], rates[0][1], p[1].name, rates[1][0], rates[1][1],
		rates[0][0]+rates[1][0], rates[0][1]+rates[1][1])
}

var downloadComplete = errors.New("download complete")

type download struct{ remaining int64 }

func (d *download) Read(buf []byte) (int, error) {
	if d.remaining == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(buf)), d.remaining))
	clear(buf[:n])
	d.remaining -= int64(n)
	return n, nil
}

func (d *download) Write(buf []byte) (int, error) {
	d.remaining -= int64(len(buf))
	if d.remaining == 0 {
		return len(buf), downloadComplete
	}
	if d.remaining < 0 {
		return 0, errors.New("unexpected test size")
	}
	return len(buf), nil
}

func (p pair) run(parent context.Context, tunnel io.ReadWriteCloser, mib uint32, client bool) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	fail := make(chan error, 6)
	start := func(f func() error) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := f(); err != nil {
				fail <- err
			}
		}()
	}
	defer func() {
		cancel()
		if tunnel != nil {
			if err := tunnel.Close(); err != nil {
				log.Printf("Tunnel cleanup: %v", err)
			}
		}
		for _, l := range p {
			l.conn.Close()
		}
		workers.Wait()
	}()
	began := time.Now()
	for _, l := range p {
		start(func() error { return l.write(ctx) })
		start(func() error { return l.read(ctx) })
	}
	if mib == 0 {
		start(func() error { return p.distribute(ctx, tunnel) })
		start(func() error { return p.merge(ctx, tunnel) })
	} else {
		test := &download{remaining: int64(mib) << 20}
		if client {
			start(func() error { return p.merge(ctx, test) })
		} else {
			start(func() error {
				err := p.distribute(ctx, test)
				if err == io.EOF {
					return nil // Client closes the session after both queues drain.
				}
				return err
			})
		}
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	last := began
	var prev [2][2]uint64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-fail:
			if err == downloadComplete {
				log.Printf("Received %d MiB in %.2fs (session average)", mib, time.Since(began).Seconds())
				p.report(began, &[2][2]uint64{})
				return nil
			}
			return err
		case <-tick.C:
			if client {
				p.report(last, &prev)
				last = time.Now()
			}
		}
	}
}
