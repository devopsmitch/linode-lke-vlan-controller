package ipam

import (
	"errors"
	"net/netip"
	"testing"
)

func set(addrs ...string) map[netip.Addr]struct{} {
	m := map[netip.Addr]struct{}{}
	for _, s := range addrs {
		m[netip.MustParseAddr(s)] = struct{}{}
	}
	return m
}

func TestParse(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"10.0.0.0/24", "10.0.0.0/24", false},
		{"10.0.0.5/24", "10.0.0.0/24", false},
		{"10.0.0.1/32", "10.0.0.1/32", false},
		{"fd00::/64", "", true},
		{"::ffff:10.0.0.0/120", "", true},
		{"10.0.0.0", "", true},
		{"", "", true},
		{"10.0.0.0/33", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := Parse(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestNext(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		used map[netip.Addr]struct{}
		want string
		err  error
	}{
		{"first host skips network", "10.0.0.0/24", nil, "10.0.0.1", nil},
		{"skips used", "10.0.0.0/24", set("10.0.0.1", "10.0.0.2"), "10.0.0.3", nil},
		{"fills gap", "10.0.0.0/24", set("10.0.0.1", "10.0.0.3"), "10.0.0.2", nil},
		{"ignores used outside cidr", "10.0.0.0/24", set("192.168.0.1"), "10.0.0.1", nil},
		{"uses last host", "10.0.0.0/30", set("10.0.0.1"), "10.0.0.2", nil},
		{"exhausted skips broadcast", "10.0.0.0/30", set("10.0.0.1", "10.0.0.2"), "", ErrExhausted},
		{"/31 first", "10.0.0.0/31", nil, "10.0.0.0", nil},
		{"/31 second", "10.0.0.0/31", set("10.0.0.0"), "10.0.0.1", nil},
		{"/31 exhausted", "10.0.0.0/31", set("10.0.0.0", "10.0.0.1"), "", ErrExhausted},
		{"/32", "10.0.0.7/32", nil, "10.0.0.7", nil},
		{"/32 exhausted", "10.0.0.7/32", set("10.0.0.7"), "", ErrExhausted},
		{"top of address space", "255.255.255.252/30", set("255.255.255.253"), "255.255.255.254", nil},
		{"top of address space exhausted", "255.255.255.252/30", set("255.255.255.253", "255.255.255.254"), "", ErrExhausted},
		{"/31 at top of address space", "255.255.255.254/31", set("255.255.255.254"), "255.255.255.255", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse(tt.cidr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Next(p, tt.used)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if tt.err == nil && got.String() != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestNextRejectsBadPrefix(t *testing.T) {
	for _, p := range []netip.Prefix{{}, netip.MustParsePrefix("fd00::/64")} {
		if _, err := Next(p, nil); err == nil || errors.Is(err, ErrExhausted) {
			t.Errorf("Next(%v) err = %v, want invalid prefix error", p, err)
		}
	}
}
