package imageprobe

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestCheckRegistry(t *testing.T) {
	p := New([]netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")})
	p.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "public.example.":
			return []netip.Addr{netip.MustParseAddr("198.51.100.7")}, nil
		case "mixed.example.":
			return []netip.Addr{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("172.31.50.2")}, nil
		}
		return nil, errors.New("no such host")
	}
	for _, registry := range []string{"public.example", "PUBLIC.example:443", "198.51.100.7:5000", "10.9.1.1:5000", "unknown.example", "[2606:4700::1]:443"} {
		if err := p.CheckRegistry(context.Background(), registry); err != nil {
			t.Errorf("%s: %v", registry, err)
		}
	}
	for _, registry := range []string{"localhost", "localhost:5000", "a.localhost", "registry:5000", "Node1", "10.0.0.1", "127.0.0.1:5000", "[::1]:5000", "[::ffff:10.0.0.1]",
		"203.0.113.9", "169.254.169.254", "127.1:80", "0x7f.1", "0x7f000001:80", "2130706433:80", "010.0.0.1", "mixed.example", "nodes.local", "localhost."} {
		if err := p.CheckRegistry(context.Background(), registry); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: %v", registry, err)
		}
	}
}
