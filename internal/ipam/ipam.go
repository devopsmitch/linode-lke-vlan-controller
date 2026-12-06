// Package ipam allocates host addresses from an IPv4 CIDR.
package ipam

import (
	"errors"
	"fmt"
	"net/netip"
)

var ErrExhausted = errors.New("no free address in CIDR")

// Parse accepts an IPv4 CIDR. Host bits are masked off, so "10.0.0.5/24"
// becomes 10.0.0.0/24.
func Parse(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid CIDR %q: %w", s, err)
	}
	if !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("CIDR %q: only IPv4 is supported", s)
	}
	return p.Masked(), nil
}

// Next returns the first host address in p that is not in used.
// Network and broadcast addresses are skipped, except in /31 and /32
// where every address is a host.
func Next(p netip.Prefix, used map[netip.Addr]struct{}) (netip.Addr, error) {
	if !p.IsValid() || !p.Addr().Is4() {
		return netip.Addr{}, fmt.Errorf("prefix %v is not an IPv4 CIDR", p)
	}
	first, last := p.Addr(), broadcast(p)
	if p.Bits() < 31 {
		first = first.Next()
	}
	for a := first; a.IsValid() && p.Contains(a); a = a.Next() {
		if p.Bits() < 31 && a == last {
			break
		}
		if _, ok := used[a]; !ok {
			return a, nil
		}
	}
	return netip.Addr{}, ErrExhausted
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	for i := range b {
		bits := min(max(p.Bits()-i*8, 0), 8)
		b[i] |= byte(0xff >> bits)
	}
	return netip.AddrFrom4(b)
}
