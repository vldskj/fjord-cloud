package imageprobe

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// insideNames are the ends of names that lead inside, whatever the API's own resolver says of them.
var insideNames = []string{".localhost", ".localdomain", ".local", ".internal"}

// CheckRegistry returns ErrBlocked for a registry, a host with an optional port, at an address images may not come
// from. The nodes look the name up again when they pull, so this does not stop a name that changes, nor a registry
// that sends them on.
func (p *Prober) CheckRegistry(ctx context.Context, registry string) error {
	blocked := fmt.Errorf("%w: %s", ErrBlocked, registry)
	host := registry
	if h, _, err := net.SplitHostPort(registry); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if address, err := netip.ParseAddr(host); err == nil {
		if !p.mayReach(address) {
			return blocked
		}
		return nil
	}
	dot := strings.LastIndexByte(host, '.')
	// A name of one part is one of the nodes' own network. One that ends in a number is an address in another
	// notation, such as 127.1 or 0x7f.1.
	if dot < 0 || host[dot+1:] == "" || strings.ContainsAny(host[dot+1:dot+2], "0123456789") ||
		slices.ContainsFunc(insideNames, func(end string) bool { return strings.HasSuffix(host, end) }) {
		return blocked
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, err := p.lookup(ctx, host+".")
	if err != nil {
		return nil // the pull fails too, and says why
	}
	if slices.ContainsFunc(addresses, func(a netip.Addr) bool { return !p.mayReach(a) }) {
		return blocked
	}
	return nil
}
