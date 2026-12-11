package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

const usage = `LinkBond · Ethernet + iPad USB

  linkbond connect             Start local browser downloads. Ctrl-C stops.
  linkbond links

Optional system-wide Linux relay

  linkbond keygen [directory]
  linkbond test [--relay SERVER_IPV4[:PORT]] [--mib 128]
  sudo ./linkbond connect --relay SERVER_IPV4[:PORT]

The relay setting in linkbond.json defaults to empty for local downloads.
Flags override config. Use --via ETHERNET_INTERFACE,USB_INTERFACE to select interfaces.`

func platformCommand(ctx context.Context, args []string) error {
	switch args[0] {
	case "links":
		if len(args) == 1 {
			return listLinks()
		}
	case "keygen":
		home, err := homeDir()
		dir := filepath.Join(home, ".linkbond")
		if len(args) == 2 && !strings.HasPrefix(args[1], "-") {
			dir = args[1]
		} else if len(args) != 1 {
			return errors.New("usage: linkbond keygen [directory]")
		} else if err != nil {
			return err
		}
		if err := generateKeys(dir); err != nil {
			return err
		}
		fmt.Printf("Created client.key and relay.key in %s. Copy only relay.key to the relay over SSH.\n", dir)
		return nil
	case "connect", "test":
		return runClient(ctx, args)
	}
	return errors.New(usage)
}

func runClient(ctx context.Context, args []string) error {
	cfg, err := loadSettings()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	server := flags.String("relay", cfg.Relay, "off-site relay IPv4 address, optionally followed by :port")
	via := flags.String("via", cfg.Via, "two comma-separated interface names (defaults to Ethernet and iPad USB)")
	key := flags.String("key", "", "override client key bundle path")
	var mib uint
	var openBrowser bool
	if args[0] == "test" {
		flags.UintVar(&mib, "mib", cfg.TestMiB, "total download size across both links in MiB")
	} else {
		flags.BoolVar(&openBrowser, "open", true, "open Safari when starting local downloads")
	}
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	if args[0] == "test" && (mib == 0 || mib > 4096) {
		return errors.New("test size must be between 1 and 4096 MiB")
	}
	if *server == "" {
		if args[0] == "test" {
			return errors.New("for a local speed check, run linkbond connect and download a file. The dashboard shows the combined speed")
		}
		if os.Geteuid() == 0 {
			return errors.New("run linkbond connect as your normal user without sudo for local downloads")
		}
		links, err := selectLinks(*via)
		if err != nil {
			return err
		}
		return serveDownloads(ctx, links, openBrowser)
	}
	if !strings.Contains(*server, ":") {
		*server += fmt.Sprintf(":%d", cfg.Port)
	}
	addr, err := netip.ParseAddrPort(*server)
	if err != nil || !addr.Addr().Is4() || !addr.Addr().IsGlobalUnicast() || addr.Port() == 0 {
		return errors.New("set relay to the Linux server's IPv4 address in linkbond.json or supply --relay SERVER_IPV4[:PORT]")
	}
	if mib == 0 && os.Geteuid() != 0 {
		return errors.New("connect requires sudo to configure the Mac tunnel")
	}
	links, err := selectLinks(*via)
	if err != nil {
		return err
	}
	if *key == "" {
		*key, err = cfg.keyFile(cfg.ClientKey)
		if err != nil {
			return err
		}
	}
	conf, err := loadTLS(*key, false)
	if err != nil {
		return err
	}
	return connect(ctx, conf, links, addr.String(), uint32(mib), dialPath)
}

func selectLinks(via string) ([2]string, error) {
	if via == "" {
		return detectLinks()
	}
	names := strings.Split(via, ",")
	if len(names) != 2 || names[0] == names[1] || names[0] == "" || names[1] == "" {
		return [2]string{}, errors.New("--via needs two distinct comma-separated interface names")
	}
	return [2]string{names[0], names[1]}, nil
}
