package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const relayDevice = "linkbond0"

// The exclusive, non-persistent device also serializes ownership of the nft table.
func createTUN() (*os.File, error) {
	fd, err := syscall.Open("/dev/net/tun", syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("/dev/net/tun: %w", err)
	}
	var req struct {
		name  [syscall.IFNAMSIZ]byte
		flags uint16
		pad   [22]byte // Linux ifreq is 40 bytes on amd64 and arm64.
	}
	copy(req.name[:], relayDevice)
	req.flags = syscall.IFF_TUN | syscall.IFF_NO_PI | syscall.IFF_TUN_EXCL
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TUNSETIFF, uintptr(unsafe.Pointer(&req)))
	if errno != 0 {
		syscall.Close(fd)
		return nil, fmt.Errorf("create %s: %w", relayDevice, errno)
	}
	// Nonblocking lets Go's poller interrupt a pending Read on Close.
	return os.NewFile(uintptr(fd), relayDevice), nil
}

func relayCommand(input, command string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w %s", command, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func relayUplink(sysctl, probe string) (int, error) {
	data, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(sysctl, ".", "/"))
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(string(data)) != "1" {
		return 0, fmt.Errorf("relay requires %s=1", sysctl)
	}
	// Route lookup only. The kernel sends no packets to the probe address.
	out, err := relayCommand("", "ip", "-j", "route", "get", probe)
	if err != nil {
		return 0, err
	}
	var routes []struct{ Dev string }
	if err := json.Unmarshal(out, &routes); err != nil || len(routes) == 0 {
		return 0, fmt.Errorf("cannot determine uplink for %s from %s", probe, out)
	}
	link, err := net.InterfaceByName(routes[0].Dev)
	if err != nil {
		return 0, err
	}
	if link.Flags&net.FlagUp == 0 || link.Flags&net.FlagLoopback != 0 {
		return 0, fmt.Errorf("invalid uplink %s for %s", link.Name, probe)
	}
	return link.Index, nil
}

type relayTunnel struct {
	*os.File
	once     sync.Once
	closeErr error
}

func (t *relayTunnel) Close() error {
	t.once.Do(func() {
		// Interrupt packet I/O before removing the filter, while we still
		// exclusively own the device.
		t.SetDeadline(time.Now())
		_, err := relayCommand("", "nft", "delete", "table", "inet", "linkbond0_managed")
		t.closeErr = errors.Join(err, t.File.Close())
	})
	return t.closeErr
}

func openTunnel(ipv6 bool) (io.ReadWriteCloser, error) {
	uplink4, err := relayUplink("net.ipv4.ip_forward", "1.1.1.1")
	if err != nil {
		return nil, err
	}
	var uplink6 int
	if ipv6 {
		uplink6, err = relayUplink("net.ipv6.conf.all.forwarding", "2606:4700:4700::1111")
		if err != nil {
			return nil, err
		}
	}
	file, err := createTUN()
	if err != nil {
		return nil, err
	}
	// Configure the table before bringing up the interface. Replace an orphan
	// from an unclean exit only when the app's own chain exists. nft -f commits
	// the entire batch atomically, and "create" rejects other existing tables.
	rules := relayRules(uplink4, uplink6)
	if _, err := relayCommand("", "nft", "list", "chain", "inet", "linkbond0_managed", "linkbond_forward"); err == nil {
		rules = "delete table inet linkbond0_managed\n" + rules
	}
	if _, err := relayCommand(rules, "nft", "-f", "-"); err != nil {
		file.Close()
		return nil, err
	}
	tun := &relayTunnel{File: file}
	commands := [][]string{
		{"link", "set", "dev", relayDevice, "mtu", "1400", "up"},
		{"-4", "addr", "add", "10.203.47.1/32", "dev", relayDevice},
		{"-4", "route", "add", "10.203.47.2/32", "dev", relayDevice, "src", "10.203.47.1"},
	}
	if ipv6 {
		commands = append(commands,
			[]string{"-6", "addr", "add", "fd47:203:47::1/128", "dev", relayDevice, "nodad"},
			[]string{"-6", "route", "add", "fd47:203:47::2/128", "dev", relayDevice, "src", "fd47:203:47::1"})
	}
	for _, args := range commands {
		if _, err := relayCommand("", "ip", args...); err != nil {
			return nil, errors.Join(err, tun.Close())
		}
	}
	return tun, nil
}

func relayRules(uplink4, uplink6 int) string {
	var input6, forward6, nat6 string
	if uplink6 != 0 {
		input6 = `iifname "linkbond0" ip6 saddr fd47:203:47::2 ip6 daddr fd47:203:47::1 accept`
		forward6 = fmt.Sprintf(`iifname "linkbond0" oif %d ip6 saddr fd47:203:47::2 ip6 daddr 2000::/3 accept
        oifname "linkbond0" iif %d ip6 daddr fd47:203:47::2 ct state established,related accept`, uplink6, uplink6)
		nat6 = fmt.Sprintf("oif %d ip6 saddr fd47:203:47::2 masquerade", uplink6)
	}
	return fmt.Sprintf(`create table inet linkbond0_managed
table inet linkbond0_managed {
    chain linkbond_input {
        type filter hook input priority filter; policy accept;
        iifname "linkbond0" ip saddr 10.203.47.2 ip daddr 10.203.47.1 accept
        %s
        iifname "linkbond0" drop
    }
    chain linkbond_forward {
        type filter hook forward priority filter; policy accept;
        iifname "linkbond0" ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3 } drop
        iifname "linkbond0" oif %d ip saddr 10.203.47.2 accept
        oifname "linkbond0" iif %d ip daddr 10.203.47.2 ct state established,related accept
        %s
        iifname "linkbond0" drop
        oifname "linkbond0" drop
    }
    chain linkbond_nat {
        type nat hook postrouting priority srcnat; policy accept;
        oif %d ip saddr 10.203.47.2 masquerade
        %s
    }
}
`, input6, uplink4, uplink4, forward6, uplink4, nat6)
}
