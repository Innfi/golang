//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
	"github.com/cilium/ebpf/rlimit"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -tags linux polmap bpf/policy.c -- -I/usr/include -Ibpf

const pinDir = "/sys/fs/bpf/polmap"

var statNames = []string{
	"packets examined",
	"allowed (specific identity)",
	"allowed (aggregate identity)",
	"DENIED by policy",
	"DROPPED (no policy)",
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "run":
		if len(os.Args) != 3 {
			usage()
		}
		err = run(os.Args[2])
	case "ipcache":
		err = ipcacheCmd(os.Args[2:])
	case "policy":
		err = policyCmd(os.Args[2:])
	case "stats":
		err = showStats()
	default:
		usage()
	}

	if err != nil {
		fmt.Fprint(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  polmap run <iface>
  polmap ipcache set <ip> <identity> | del <ip> | dump
  polmap policy add|del --identity N [--proto tcp|udp] [--ports P|LO-HI] [--deny]
  polmap policy dump
  polmap stats
`)
	os.Exit(2)
}

func run(ifaceName string) error {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return fmt.Errorf("interface %q: %w", ifaceName, err)
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		return fmt.Errorf("memlock err: %w", err)
	}
	if err := os.MkdirAll(pinDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", pinDir, err)
	}

	var objs polmapObjects
	if err := loadPolmapObjects(&objs, &ebpf.CollectionOptions{
		Maps: ebpf.MapOptions{PinPath: pinDir},
	}); err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			return fmt.Errorf("verifier rejects program:\n%+v", ve)
		}
		return fmt.Errorf("object loaded: %w", err)
	}
	defer objs.Close()

	l, err := link.AttachTCX(link.TCXOptions{
		Interface: iface.Index,
		Program:   objs.PolicyIngress,
		Attach:    ebpf.AttachTCXIngress,
	})
	if err != nil {
		return fmt.Errorf("tcx ingress attach requires kernel 6.6+:%w", err)
	}
	defer l.Close()

	rd, err := ringbuf.NewReader(objs.Events)
	if err != nil {
		return fmt.Errorf("ringbuf open: %w", err)
	}
	defer rd.Close()

	fmt.Printf("%s ingress attached\n", ifaceName)
	fmt.Printf("map pinned: %s\n", pinDir)
	fmt.Printf("default denied without policy\n\n")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; rd.Close() }()

	var ev polmapVerdictEvent
	for {

	}
}
