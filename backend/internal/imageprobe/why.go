package imageprobe

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Why says for a log what came of asking for an image: the host in sourceURL and the reason, quoted, as a server may have
// sent anything. The rest of a URL, also of one the server led on to, can hold a password or a signature.
func Why(sourceURL string, err error) string {
	host, reason := "", err.Error()
	if source, parseErr := url.Parse(sourceURL); parseErr == nil {
		host = source.Host
	}
	var failed *url.Error // it says the whole URL
	if errors.As(err, &failed) {
		reason = failed.Err.Error()
		switch {
		case failed.Op == "parse": // the reason has a part of it, too
			reason = "the url cannot be read"
		case strings.Contains(reason, "Location header"): // net/http puts all of the header in
			reason = "the server's redirect cannot be read"
		}
	}
	return fmt.Sprintf("%q: %.300q", host, reason)
}
