package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
)

const usage = "sudo ./linkbond relay [--key relay.key] [--listen :7443] [--ipv6]\nFlags override linkbond.json beside the executable."

func platformCommand(ctx context.Context, args []string) error {
	if args[0] != "relay" {
		return errors.New(usage)
	}
	cfg, err := loadSettings()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("relay", flag.ContinueOnError)
	key := flags.String("key", "", "override private relay bundle path")
	listen := flags.String("listen", fmt.Sprintf(":%d", cfg.Port), "listening IPv4 address and TCP port")
	ipv6 := flags.Bool("ipv6", cfg.RelayIPv6, "also tunnel global IPv6 (requires IPv6 uplink and forwarding)")
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	if *key == "" {
		*key, err = cfg.keyFile(cfg.RelayKey)
		if err != nil {
			return err
		}
	}
	conf, err := loadTLS(*key, true)
	if err != nil {
		return err
	}
	listener, err := tls.Listen("tcp4", *listen, conf)
	if err != nil {
		return err
	}
	log.Printf("Listening on %s. Tunnel created when both links authenticate.", listener.Addr())
	return serve(ctx, listener, *ipv6)
}
