package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

type delayedConn struct {
	net.Conn
	release <-chan struct{}
	ctx     context.Context
}

func (c delayedConn) Write(b []byte) (int, error) {
	select {
	case <-c.release:
		return c.Conn.Write(b)
	case <-c.ctx.Done():
		return 0, c.ctx.Err()
	}
}

func TestBondReordersAndClosesBothWays(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	release := make(chan struct{})
	slowA, slowB := net.Pipe()
	fastA, fastB := net.Pipe()
	ends := [2]pair{
		{newLane(delayedConn{slowA, release, ctx}, "slow"), newLane(fastA, "fast")},
		{newLane(delayedConn{slowB, release, ctx}, "slow"), newLane(fastB, "fast")},
	}
	var hosts [2]net.Conn
	var done [2]chan error
	for i, p := range ends {
		host, tunnel := net.Pipe()
		defer host.Close()
		host.SetDeadline(deadline)
		hosts[i] = host
		done[i] = make(chan error, 1)
		go func() { done[i] <- p.run(ctx, tunnel, 0, i == 0) }()
	}

	payload := func(side, seq int) []byte {
		data := bytes.Repeat([]byte{byte(side)}, mtu-seq%256)
		binary.BigEndian.PutUint32(data, uint32(seq))
		return data
	}
	// Exceed both send queues while packet zero is held on the slow link.
	// The fast link must deliver later packets for these writes to complete.
	const packets = 512
	for seq := range packets {
		for side, host := range hosts {
			if _, err := host.Write(payload(side, seq)); err != nil {
				t.Fatalf("side %d sending %d: %v", side, seq, err)
			}
		}
	}
	close(release)
	var buf [mtu]byte
	for seq := range packets {
		for side, host := range hosts {
			n, err := host.Read(buf[:])
			if err != nil || !bytes.Equal(buf[:n], payload(1-side, seq)) {
				t.Fatalf("side %d receiving %d: %d bytes, %v", side, seq, n, err)
			}
		}
	}
	// EOF from the first host must stop both bonds and close the peer's tunnel.
	hosts[0].Close()
	for side, result := range done {
		select {
		case err := <-result:
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("side %d shutdown: %v", side, err)
			}
		case <-ctx.Done():
			t.Fatalf("side %d failed to stop", side)
		}
		for _, l := range ends[side] {
			if l.tx.Load() == 0 || l.rx.Load() == 0 {
				t.Fatalf("side %d lane %s missing traffic", side, l.name)
			}
		}
	}
	if _, err := hosts[1].Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("peer tunnel still open: %v", err)
	}
}

// Read the complete server flight off the synchronous pipe before TLS sends
// an alert. Otherwise the server and client can both be blocked writing.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func TestMutualTLS(t *testing.T) {
	configs := func() (*tls.Config, *tls.Config) {
		dir := t.TempDir()
		if err := generateKeys(dir); err != nil {
			t.Fatal(err)
		}
		client, err := loadTLS(filepath.Join(dir, "client.key"), false)
		if err != nil {
			t.Fatal(err)
		}
		relay, err := loadTLS(filepath.Join(dir, "relay.key"), true)
		if err != nil {
			t.Fatal(err)
		}
		return client, relay
	}
	client, relay := configs()
	otherClient, otherRelay := configs()
	for _, role := range []string{"matched", "wrong client", "wrong relay"} {
		t.Run(role, func(t *testing.T) {
			c, s := client.Clone(), relay.Clone()
			switch role {
			case "wrong client":
				c.Certificates = otherClient.Certificates
			case "wrong relay":
				s.Certificates = otherRelay.Certificates
			}
			a, b := net.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer b.Close()
				done <- tls.Server(b, s).HandshakeContext(ctx)
			}()
			conn := bufferedConn{a, bufio.NewReaderSize(a, 64<<10)}
			clientErr := tls.Client(conn, c).HandshakeContext(ctx)
			a.Close()
			relayErr := <-done
			var certErr *tls.CertificateVerificationError
			switch role {
			case "matched":
				if clientErr != nil || relayErr != nil {
					t.Fatalf("handshake failed: %v / %v", clientErr, relayErr)
				}
			case "wrong client":
				if !errors.As(relayErr, &certErr) {
					t.Fatalf("expected relay to reject client certificate, got %v", relayErr)
				}
			case "wrong relay":
				if !errors.As(clientErr, &certErr) {
					t.Fatalf("expected client to reject relay certificate, got %v", clientErr)
				}
			}
		})
	}
}
