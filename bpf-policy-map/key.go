package main

import (
	"encoding/binary"
	"fmt"
)

const (
	StaticPrefixBits = 40
	ProtoPrefixBits  = 8
	PortPrefixBits   = 16
	FullPrefixBits   = StaticPrefixBits + ProtoPrefixBits + PortPrefixBits // 64
)

const (
	DirIngress uint8 = 0
	DirEgress  uint8 = 1
)

const (
	IdentityUnknown      uint32 = 0
	IdentityHost         uint32 = 1
	IdentityWorld        uint32 = 2
	IdentityAggWorld     uint32 = 13
	IdentityMinAllocated uint32 = 100
)

const PrecedenceMax uint32 = 0xFFFFFFFF

type PolicyKey struct {
	PrefixLen uint32
	Identity  uint32
	Dir       uint8
	Proto     uint8
	DPort     uint16
}

type PolicyEntry struct {
	Deny       uint8
	PrefixBits uint8
	_          uint16
	Precedence uint32
}

func Htons(p uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], p)
	return binary.NativeEndian.Uint16(b[:])
}

func Ntohs(p uint16) uint16 {
	var b [2]byte
	binary.NativeEndian.PutUint16(b[:], p)
	return binary.BigEndian.Uint16(b[:])
}

type PortPrefix struct {
	Port uint16
	Bits uint8
}

func (p PortPrefix) String() string {
	return fmt.Sprintf("%d/%d", p.Port, p.Bits)
}

func (p PortPrefix) Span() uint32 {
	return 1 << (PortPrefixBits - uint32(p.Bits))
}

func PortPrefixes(lo, hi uint16) []PortPrefix {
	if lo > hi {
		return nil
	}
	var out []PortPrefix
	l, h := uint32(lo), uint32(hi)
	for l <= h {
		n := uint32(0)
		for n < PortPrefixBits {
			size := uint32(1) << (n + 1)
			if l%size != 0 {
				break
			}
			if l+size-1 > h {
				break
			}
			n++
		}
		out = append(out, PortPrefix{Port: uint16(l), Bits: uint8(PortPrefixBits - n)})
		l += 1 << n
		if l > 0xFFFF {
			break
		}
	}
	return out
}

type Rule struct {
	Identity uint32
	Dir      uint8
	Proto    uint8  // 0 = any protocol
	PortLo   uint16 // 0,0 = any port
	PortHi   uint16
	Deny     bool
}

func (r Rule) AnyPort() bool { return r.PortLo == 0 && r.PortHi == 0 }

func (r Rule) Keys() ([]PolicyKey, []PolicyEntry, error) {
	if r.PortLo > r.PortHi {
		return nil, nil, fmt.Errorf("port range inversed: %d-%d", r.PortLo, r.PortHi)
	}
	if r.Proto == 0 && !r.AnyPort() {
		return nil, nil, fmt.Errorf("cannot set port without protocol")
	}

	precedence := uint32(0)
	deny := uint8(0)
	if r.Deny {
		deny = 1
		precedence = PrecedenceMax
	}

	mk := func(proto uint8, dport uint16, relBits uint8) (PolicyKey, PolicyEntry) {
		return PolicyKey{
				PrefixLen: uint32(StaticPrefixBits) + uint32(relBits),
				Identity:  r.Identity,
				Dir:       r.Dir,
				Proto:     proto,
				DPort:     Htons(dport),
			}, PolicyEntry{
				Deny:       deny,
				PrefixBits: relBits,
				Precedence: precedence,
			}
	}

	if r.Proto == 0 {
		k, v := mk(0, 0, 0)
		return []PolicyKey{k}, []PolicyEntry{v}, nil
	}

	if r.AnyPort() {
		k, v := mk(r.Proto, 0, ProtoPrefixBits)
		return []PolicyKey{k}, []PolicyEntry{v}, nil
	}

	var keys []PolicyKey
	var vals []PolicyEntry
	for _, pp := range PortPrefixes(r.PortLo, r.PortHi) {
		rel := ProtoPrefixBits + uint8(pp.Bits)
		k, v := mk(r.Proto, pp.Port, rel)
		keys = append(keys, k)
		vals = append(vals, v)
	}
	return keys, vals, nil
}

func LookupKey(identity uint32, dir, proto uint8, dport uint16) PolicyKey {
	return PolicyKey{
		PrefixLen: FullPrefixBits,
		Identity:  identity,
		Dir:       dir,
		Proto:     proto,
		DPort:     Htons(dport),
	}
}

func AggregateFor(id uint32) uint32 {
	switch id {
	case IdentityUnknown, IdentityAggWorld:
		return id
	}
	if id < IdentityMinAllocated {
		return IdentityUnknown
	}
	return IdentityAggWorld
}
