package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// A utun datagram starts with a four-byte, big-endian address family.
// The tunnel has one reader and one writer, each with its own buffer.
type utun struct {
	*os.File
	name string
	rx   [4 + mtu + 1]byte
	tx   [4 + mtu]byte
}

func (t *utun) Read(packet []byte) (int, error) {
	for {
		n, err := t.File.Read(t.rx[:])
		if err != nil {
			return 0, err
		}
		if n <= 4 || n > 4+mtu {
			continue
		}
		if n-4 > len(packet) {
			return 0, io.ErrShortBuffer
		}
		return copy(packet, t.rx[4:n]), nil
	}
}

func (t *utun) Write(packet []byte) (int, error) {
	if len(packet) == 0 || len(packet) > mtu {
		return 0, fmt.Errorf("invalid IP packet length %d", len(packet))
	}
	switch packet[0] >> 4 {
	case 4:
		t.tx[3] = syscall.AF_INET
	case 6:
		t.tx[3] = syscall.AF_INET6
	default:
		return 0, fmt.Errorf("invalid IP version %d", packet[0]>>4)
	}
	copy(t.tx[4:], packet)
	_, err := t.File.Write(t.tx[:4+len(packet)])
	if err != nil {
		return 0, err
	}
	return len(packet), nil
}

func newUtun() (*utun, error) {
	// Darwin kernel control ABI from sys/kern_control.h and net/if_utun.h.
	const (
		sysprotoControl = 2
		afSysControl    = 2
		ctlIOCGInfo     = 0xc0644e03
		utunIfname      = 2
		utunMaxPending  = 16
	)
	fd, err := syscall.Socket(syscall.AF_SYSTEM, syscall.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	defer func() {
		if fd >= 0 {
			syscall.Close(fd)
		}
	}()
	var info struct {
		id   uint32
		name [96]byte
	}
	copy(info.name[:], "com.apple.net.utun_control")
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ctlIOCGInfo, uintptr(unsafe.Pointer(&info)))
	if errno != 0 {
		return nil, fmt.Errorf("find utun control: %w", errno)
	}
	addr := struct {
		length, family uint8
		protocol       uint16
		id, unit       uint32
		reserved       [5]uint32
	}{family: syscall.AF_SYSTEM, protocol: afSysControl, id: info.id}
	addr.length = uint8(unsafe.Sizeof(addr)) // Unit zero requests the next free interface.
	_, _, errno = syscall.Syscall(syscall.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&addr)), unsafe.Sizeof(addr))
	if errno != 0 {
		return nil, fmt.Errorf("create utun: %w", errno)
	}
	var nameBuf [syscall.IFNAMSIZ]byte
	size := uint32(len(nameBuf))
	_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, uintptr(fd), sysprotoControl, utunIfname,
		uintptr(unsafe.Pointer(&nameBuf)), uintptr(unsafe.Pointer(&size)), 0)
	if errno != 0 {
		return nil, fmt.Errorf("get utun name: %w", errno)
	}
	name := strings.TrimRight(string(nameBuf[:]), "\x00")
	// The kernel defaults to one pending packet. Allow short bursts when supported.
	_ = syscall.SetsockoptInt(fd, sysprotoControl, utunMaxPending, 128)
	// Nonblocking sockets join Go's poller, so Close interrupts Read.
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	fd = -1 // Ownership moved to file.
	return &utun{File: file, name: name}, nil
}

func openTunnel(ipv6 bool) (io.ReadWriteCloser, error) {
	// Avoid claiming addresses already in use on a directly connected network.
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	local, peer := net.ParseIP("10.203.47.2"), net.ParseIP("10.203.47.1")
	_, subnet6, _ := net.ParseCIDR("fd47:203:47::/64")
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if ok && (network.Contains(local) || network.Contains(peer) ||
			ipv6 && (network.Contains(subnet6.IP) || subnet6.Contains(network.IP))) {
			return nil, fmt.Errorf("tunnel addresses overlap existing network %s", network)
		}
	}
	t, err := newUtun()
	if err != nil {
		return nil, err
	}
	commands := [][]string{
		{"/sbin/ifconfig", t.name, "inet", local.String(), peer.String(), "netmask", "255.255.255.255", "mtu", strconv.Itoa(mtu), "up"},
	}
	if ipv6 {
		commands = append(commands, []string{"/sbin/ifconfig", t.name, "inet6", "fd47:203:47::2/64", "alias"})
	}
	commands = append(commands,
		[]string{"/sbin/route", "-n", "add", "-inet", "0.0.0.0/1", "-interface", t.name},
		[]string{"/sbin/route", "-n", "add", "-inet", "128.0.0.0/1", "-interface", t.name},
	)
	if ipv6 {
		commands = append(commands, []string{"/sbin/route", "-n", "add", "-inet6", "2000::/3", "-interface", t.name})
	}
	for _, args := range commands {
		output, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		message := strings.TrimSpace(string(output))
		// Darwin route can print "File exists" and still return status zero.
		if err == nil && args[0] == "/sbin/route" && !strings.HasSuffix(message, "gateway "+t.name) {
			err = fmt.Errorf("route add failed")
		}
		if err != nil {
			// Detaching the utun also removes all routes referencing it.
			t.Close()
			return nil, fmt.Errorf("%s: %w %s", strings.Join(args, " "), err, message)
		}
	}
	return t, nil
}

func linkIPv4(link *net.Interface) (net.IP, error) {
	if !strings.HasPrefix(link.Name, "en") {
		return nil, fmt.Errorf("select an en interface")
	}
	if link.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("down")
	}
	addrs, err := link.Addrs()
	if err != nil {
		return nil, err
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok && network.IP.To4() != nil && network.IP.IsGlobalUnicast() {
			return network.IP, nil
		}
	}
	return nil, fmt.Errorf("no usable IPv4 address")
}

func dialPath(ctx context.Context, iface, address string) (net.Conn, error) {
	return dialInterface(ctx, iface, address, false)
}

func dialInterface(ctx context.Context, iface, address string, publicOnly bool) (net.Conn, error) {
	link, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, err
	}
	ip, err := linkIPv4(link)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", iface, err)
	}
	d := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: ip},
		Control: func(_, destination string, raw syscall.RawConn) error {
			// Check the resolved destination on every browser request, including redirects.
			if publicOnly && !publicAddress(destination) {
				return fmt.Errorf("downloads require a public IPv4 address")
			}
			var bindErr error
			err := raw.Control(func(fd uintptr) {
				// Scope the route lookup to this interface even after installing /1 routes.
				bindErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_BOUND_IF, link.Index)
			})
			if err != nil {
				return err
			}
			return bindErr
		},
	}
	return d.DialContext(ctx, "tcp4", address)
}

type networkService struct {
	device, name, port string
	disabled           bool
}

func networkServices() []networkService {
	// Service order also lists remembered USB devices while disconnected.
	output, err := exec.Command("/usr/sbin/networksetup", "-listnetworkserviceorder").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Unable to read network service names:", err)
		return nil
	}
	var services []networkService
	var service networkService
	for _, line := range strings.Split(string(output), "\n") {
		if port, device, ok := strings.Cut(line, ", Device: "); ok {
			service.port = strings.TrimPrefix(port, "(Hardware Port: ")
			service.device = strings.TrimSuffix(device, ")")
			if strings.HasPrefix(service.device, "en") {
				services = append(services, service)
			}
		} else if order, name, ok := strings.Cut(line, ") "); ok {
			service.name = name
			service.disabled = strings.Contains(order, "*")
		}
	}
	return services
}

func (s networkService) ipv4() (net.IP, error) {
	if s.disabled {
		return nil, fmt.Errorf("disabled, enable in Network settings")
	}
	link, err := net.InterfaceByName(s.device)
	if err != nil {
		return nil, fmt.Errorf("disconnected")
	}
	return linkIPv4(link)
}

func detectLinks() ([2]string, error) {
	var devices [2]string
	services := networkServices()
	for i, target := range []string{"Ethernet", "iPad USB"} {
		reason := "service missing"
		for _, s := range services {
			if s.port != target && s.name != target {
				continue
			}
			if _, err := s.ipv4(); err != nil {
				reason = s.device + " " + err.Error()
				continue
			}
			devices[i] = s.device
			break
		}
		if devices[i] == "" {
			if target == "iPad USB" {
				return devices, fmt.Errorf("iPad USB: %s. Enable Personal Hotspot, trust this Mac and turn off Disable Unless Needed for iPad USB in Network settings. Use --via for other device names", reason)
			}
			return devices, fmt.Errorf("%s: %s. Check both connections or select devices with --via", target, reason)
		}
	}
	if devices[0] == devices[1] {
		return devices, fmt.Errorf("ambiguous service names, select two different devices with --via")
	}
	return devices, nil
}

func listLinks() error {
	links, err := net.Interfaces()
	if err != nil {
		return err
	}
	shown := make(map[string]bool)
	fmt.Printf("%-10s %-24s %s\n", "DEVICE", "SERVICE", "IPv4 / STATUS")
	for _, s := range networkServices() {
		ip, err := s.ipv4()
		status := ip.String()
		if err != nil {
			status = err.Error()
		}
		fmt.Printf("%-10s %-24s %s\n", s.device, s.name, status)
		shown[s.device] = true
	}
	for _, link := range links {
		if !shown[link.Name] {
			if ip, err := linkIPv4(&link); err == nil {
				fmt.Printf("%-10s %-24s %s\n", link.Name, "-", ip)
			}
		}
	}
	return nil
}
