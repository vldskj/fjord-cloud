package httpapi

import (
	"net/netip"
	"regexp"
	"strings"
)

// What is read in place of where the servers behind the cloud are.
const (
	someStorage = "the storage"
	someAddress = "an internal address"
	someService = "a service of the cluster"
)

var (
	// A share of a file server, as mount takes it: server:/path. Not the bin:/sbin of a PATH, nor the start of a URL.
	storageShare = regexp.MustCompile(`(^|[\s"'(=,])(?:\[[0-9a-fA-F:]+\]|[A-Za-z0-9][A-Za-z0-9.-]*):/[^\s"',;/][^\s"',;]*`)
	// An address, with the port or the length of the prefix after it.
	anyAddress     = regexp.MustCompile(`(?:\[[0-9a-fA-F:]+\]|[0-9]+(?:\.[0-9]+)+)(?::[0-9]+|/[0-9]+)?`)
	clusterService = regexp.MustCompile(`\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.svc\b(?:\.[a-z0-9-]+)*(?::[0-9]+)?`)

	sharedAddresses = netip.MustParsePrefix("100.64.0.0/10")
)

// hideStorage replaces the shares of file servers.
func hideStorage(text string) string {
	return storageShare.ReplaceAllStringFunc(text, func(found string) string {
		at := storageShare.FindStringSubmatchIndex(found)
		return found[at[2]:at[3]] + someStorage + found[len(strings.TrimRight(found, ":.)")):]
	})
}

// hideServers replaces the shares of file servers, the addresses that lead nowhere outside, and the names of the
// cluster's services. Public addresses stay: they are of what the user named, such as where an image comes from.
func hideServers(text string) string {
	text = anyAddress.ReplaceAllStringFunc(hideStorage(text), func(found string) string {
		address := found
		if inside, _, bracket := strings.Cut(strings.TrimPrefix(found, "["), "]"); bracket {
			address = inside
		} else if end := strings.IndexAny(found, ":/"); end >= 0 {
			address = found[:end]
		}
		if ip, err := netip.ParseAddr(address); err != nil || !internalAddress(ip.Unmap()) {
			return found
		}
		return someAddress
	})
	return clusterService.ReplaceAllString(text, someService)
}

func internalAddress(ip netip.Addr) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || sharedAddresses.Contains(ip)
}
