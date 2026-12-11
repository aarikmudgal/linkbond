package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"time"
)

// Pair only authenticated paths belonging to the same run and protocol.
type hello struct {
	Version uint8
	ID      [16]byte
	MiB     uint32
	Index   uint8
}

type ready struct {
	Version uint8
	IPv6    bool
	Source  [4]byte
}

const version = 1
const startup = 20 * time.Second

type dialFunc func(context.Context, string, string) (net.Conn, error)

func connect(ctx context.Context, config *tls.Config, devices [2]string, addr string, mib uint32, dial dialFunc) error {
	setup, cancel := context.WithTimeout(ctx, startup)
	defer cancel()
	deadline, _ := setup.Deadline()
	h := hello{Version: version, MiB: mib}
	rand.Read(h.ID[:])
	var p pair
	for i, name := range devices {
		sock, err := dial(setup, name, addr)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		defer sock.Close()
		stop := context.AfterFunc(ctx, func() { sock.Close() })
		defer stop()
		sock.SetDeadline(deadline)
		c := tls.Client(sock, config)
		h.Index = uint8(i)
		if err := binary.Write(c, binary.BigEndian, h); err != nil {
			return fmt.Errorf("%s handshake: %w", name, err)
		}
		p[i] = newLane(c, name)
	}
	var replies [2]ready
	for i, l := range p {
		if err := binary.Read(l.conn, binary.BigEndian, &replies[i]); err != nil {
			return fmt.Errorf("%s: relay did not accept both paths, check relay log: %w", l.name, err)
		}
		if replies[i].Version != version || replies[i].IPv6 != replies[0].IPv6 {
			return fmt.Errorf("incompatible relay configuration")
		}
		log.Printf("%s authenticated via %s", l.name, net.IP(replies[i].Source[:]))
		l.conn.SetDeadline(time.Time{})
	}
	if replies[0].Source == replies[1].Source {
		log.Print("Both paths have the same external IPv4 address. Check that the uplinks are independent.")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if mib > 0 {
		return p.run(ctx, nil, mib, true)
	}
	ipv6 := replies[0].IPv6
	tun, err := openTunnel(ipv6)
	if err != nil {
		return err
	}
	log.Print("Bond active. Ctrl-C disconnects.")
	if !ipv6 {
		log.Print("IPv4 only. IPv6 uses the normal network.")
	}
	return p.run(ctx, tun, 0, true)
}

type arriving struct {
	conn  net.Conn
	hello hello
}

// Bound outstanding handshakes and keep unauthenticated connections out of
// session pairing. A stalled stranger cannot take the missing path's slot.
func listenPaths(ctx context.Context, listener net.Listener, incoming chan<- arriving) error {
	limit := make(chan struct{}, 32)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		select {
		case limit <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		go func() {
			defer func() { <-limit }()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			conn.SetDeadline(time.Now().Add(6 * time.Second))
			var h hello
			if err := binary.Read(conn, binary.BigEndian, &h); err != nil || h.Version != version || h.Index > 1 || h.MiB > 4096 {
				conn.Close()
				return
			}
			conn.SetDeadline(time.Now().Add(startup))
			select {
			case incoming <- arriving{conn, h}:
			case <-ctx.Done():
				conn.Close()
			case <-time.After(3 * time.Second):
				conn.Close()
			}
		}()
	}
}

func serve(ctx context.Context, listener net.Listener, ipv6 bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer listener.Close()
	incoming := make(chan arriving)
	failure := make(chan error, 1)
	go func() { failure <- listenPaths(ctx, listener, incoming) }()
	var first *arriving
	var timeout <-chan time.Time
	defer func() {
		if first != nil {
			first.conn.Close()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failure:
			return err
		case <-timeout:
			first.conn.Close()
			first, timeout = nil, nil
		case next := <-incoming:
			if first != nil && first.hello.ID != next.hello.ID {
				first.conn.Close()
				first = nil
			}
			if first == nil {
				first, timeout = &next, time.After(startup)
				continue
			}
			if first.hello.Index == next.hello.Index || first.hello.MiB != next.hello.MiB {
				next.conn.Close()
				continue
			}
			if err := relaySession(ctx, *first, next, ipv6); err != nil {
				log.Printf("Session ended: %v", err)
			}
			first, timeout = nil, nil
		}
	}
}

func relaySession(ctx context.Context, a, b arriving, ipv6 bool) error {
	defer a.conn.Close()
	defer b.conn.Close()
	mib := a.hello.MiB
	var tun io.ReadWriteCloser
	if mib == 0 {
		var err error
		tun, err = openTunnel(ipv6)
		if err != nil {
			return err
		}
	}
	var p pair
	for _, path := range []arriving{a, b} {
		c := path.conn
		source := c.RemoteAddr().(*net.TCPAddr).IP.To4()
		reply := ready{Version: version, IPv6: ipv6}
		copy(reply.Source[:], source)
		if err := binary.Write(c, binary.BigEndian, reply); err != nil {
			if tun != nil {
				tun.Close()
			}
			return err
		}
		c.SetDeadline(time.Time{})
		p[path.hello.Index] = newLane(c, source.String())
	}
	log.Printf("Paired %s and %s", p[0].name, p[1].name)
	return p.run(ctx, tun, mib, false)
}
