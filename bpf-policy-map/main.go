//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cilium/cilium/pkg/ebpf"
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
		rec, err := rd.Read()
		if err != nil {
			if errors.Is(err, ringbuf.ErrClosed) {
				fmt.Println("\ndetach")
				return nil
			}

			fmt.Fprintf(os.Stderr, "ringbug read: %v\n", err)
			continue
		}

		if err := binary.Read(bytes.NewReader(rec.RawSample), binary.NativeEndian, &ev); err != nil {
			fmt.Fprintf(os.Stderr, "event parsing: %v\n", err)

			continue
		}

		var v, how string
		switch ev.Verdict {
		case 0:
			v = "ALLOW"
			how = fmt.Sprintf("prefixlen: %d", ev.MatchedPrefixlen)
			if ev.ViaAgg != 0 {
				how += " (aggregation)"
			}
		case 1:
			v = "DENY"
			how = fmt.Sprintf("prefixlen: %d", ev.MatchedPrefixlen)
		default:
			v = "DROP"
			how = "no maching"
		}

		fmt.Printf("%s %s src=%-15s id=%-6d %s/%-5d %s\n",
			time.Now().Format("15:04:05.000"), v,
			ipv4(ev.Saddr), ev.Identity,
			protoName(ev.Protocol), Ntohs(ev.Dport), how)
	}
}

func ipcacheCmd(args []string) error {
	if len(args) == 0 {
		usage()
	}

	m, err := openPinned("ipcache")
	if err != nil {
		return err
	}
	defer m.Close()

	switch args[0] {
	case "set":
		if len(args) != 3 {
			usage()
		}
		key, err := ipKey(args[1])
		if err != nil {
			return err
		}

		id, err := strconv.ParseUint(args[2], 10, 32)
		if err != nil {
			return fmt.Errorf("identity parsing: %w", err)
		}
		if err := m.Put(key, uint32(id)); err != nil {
			return fmt.Errorf("ipcache write: %w", err)
		}
		fmt.Printf("%s -> identity %d\n", args[1], id)

	case "del":
		if len(args) != 2 {
			usage()
		}
		key, err := ipKey(args[1])
		if err != nil {
			return err
		}

		if err := m.Delete(key); err != nil {
			if errors.Is(err, ebpf.ErrKeyNotExist) {
				fmt.Printf("%s not in ipcache\n", args[1])
				return nil
			}

			return err
		}

		fmt.Printf("delete %s\n", args[1])

	case "dump":
		var k uint32
		var id uint32
		n := 0
		it := m.Iterate()
		fmt.Printf("%-18s %s\n", "IP", "IDENTITY")
		for it.Next(&k, &id) {
			n++
			fmt.Printf("%-18s %d\n", ipv4(k), id)
		}
		if err := it.Err(); err != nil {
			return err
		}
		if n == 0 {
			fmt.Println("empty")
		}

	default:
		usage()
	}

	return nil
}

func openPinned(name string) (*ebpf.Map, error) {
	m, err := ebpf.LoadPinnedMap(filepath.Join(pinDir, name), nil)
	if err != nil {
		return nil, fmt.Errorf("open pinned %s  (check lpolmap run): %w", name, err)
	}
	return m, nil
}

func ipKey(s string) (uint32, error) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return 0, fmt.Errorf("IP parsing: %w", err)
	}
	if !a.Is4() {
		return 0, fmt.Errorf("supports only ipv4")
	}
	b := a.As4()
	return binary.NativeEndian.Uint32(b[:]), nil
}

func ipv4(be uint32) string {
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], be)
	return netip.AddrFrom4(b).String()
}

func parsePorts(s string) (uint16, uint16, error) {
	lo, hi, found := strings.Cut(s, "-")
	a, err := strconv.ParseUint(strings.TrimSpace(lo), 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("port parsed: %w", err)
	}
	if !found {
		return uint16(a), uint16(a), nil
	}
	b, err := strconv.ParseUint(strings.TrimSpace(hi), 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("port parsed: %w", err)
	}
	return uint16(a), uint16(b), nil
}

func protoName(p uint8) string {
	switch p {
	case 0:
		return "any"
	case 1:
		return "ICMP"
	case 6:
		return "TCP"
	case 17:
		return "UDP"
	default:
		return strconv.Itoa(int(p))
	}
}
