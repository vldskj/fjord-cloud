package httpapi

import (
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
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

// serverAndPath returns a web address with its server and path only, or nothing when it cannot be read.
func serverAndPath(address string) string {
	whole, err := url.Parse(address)
	if err != nil || whole.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: whole.Scheme, Host: whole.Host, Path: whole.Path, RawPath: whole.RawPath}).String()
}

var webAddress = regexp.MustCompile(`(?i)\bhttps?://[^\s"<>\\]+`)

// shortAddresses leaves the web addresses in text their servers and paths.
func shortAddresses(text string) string {
	return webAddress.ReplaceAllStringFunc(text, func(found string) string {
		address := strings.TrimRight(found, "'.,;:!)")
		short := serverAndPath(address)
		if short == "" {
			short = "an address"
		}
		return short + found[len(address):]
	})
}

// hideShares replaces the servers and paths of the shares that are known, with what follows them, such as a disk's name.
// A path of one part, such as /data, may as well be a user's own: it goes only with its server before it.
func hideShares(text string, shares []domain.StorageShare) string {
	for _, share := range shares {
		text = hideShare(text, share.Server)
		if path := strings.TrimRight(share.Share, "/"); strings.Count(path, "/") > 1 {
			text = hideShare(text, path)
		}
	}
	return text
}

// restOfShare is what belongs to a share after its server or path.
var restOfShare = regexp.MustCompile(`^[:#/][^\s"',;)]*`)

func hideShare(text, what string) string {
	if what == "" {
		return text
	}
	var out strings.Builder
	small, what := lowerASCII(text), lowerASCII(what)
	done, from := 0, 0
	for {
		at := strings.Index(small[from:], what)
		if at < 0 {
			break
		}
		start, end := from+at, from+at+len(what)
		from = start + 1
		if start > 0 && (inName(text[start-1]) || text[start-1] == '.' || text[start-1] == '~') {
			continue // the end of another name
		}
		if start > done && text[start-1] == '[' && end < len(text) && text[end] == ']' {
			start, end = start-1, end+1
		}
		rest := text[end:]
		if rest != "" && inName(rest[0]) || len(rest) > 1 && rest[0] == '.' && inName(rest[1]) {
			continue // the beginning of another name
		}
		end += len(strings.TrimRight(restOfShare.FindString(rest), ":."))
		out.WriteString(text[done:start])
		out.WriteString(someStorage)
		done, from = end, end
	}
	out.WriteString(text[done:])
	return out.String()
}

// lowerASCII keeps every byte where it is, which strings.ToLower does not.
func lowerASCII(text string) string {
	small := []byte(text)
	for i, c := range small {
		if 'A' <= c && c <= 'Z' {
			small[i] = c + 'a' - 'A'
		}
	}
	return string(small)
}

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
