package httpapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// What members read in place of a host's name, and in place of the cluster's words while the names are not known.
const (
	someHost     = "a host"
	wordsUnknown = "the details cannot be shown at the moment"
)

// clusterWords are the fields that may have the cluster's own words. None has something that a user wrote.
var clusterWords = map[string]bool{"message": true, "statusMessage": true, "failureMessage": true, "revertError": true, "restoreError": true,
	"growMessage": true, "rootDiskGrowMessage": true, "reason": true, "checkError": true}

// memberWriter answers somebody who is no admin: which hosts there are is only for admins to know. The answers of all
// routes go through writeJSON, so a route that is added is covered too.
type memberWriter struct {
	http.ResponseWriter
	// hosts has the names and addresses of the hosts, and whether these are all; nil when there is no cluster.
	hosts func() (names []string, known bool)
	// shares has where the disks are kept, and whether that was read; nil when there is no cluster.
	shares func() (shares []domain.StorageShare, known bool)
}

func (w *memberWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack is for consoles, whose library asks for it by this name.
func (w *memberWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// forMember returns the writer that hides the hosts, when w is or wraps one.
func forMember(w http.ResponseWriter) *memberWriter {
	for {
		if m, ok := w.(*memberWriter); ok {
			return m
		}
		inner, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = inner.Unwrap()
	}
}

// withoutHosts returns value as it may be shown to a member.
func (w *memberWriter) withoutHosts(value any) (any, error) {
	text, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var plain any
	if err := decoder.Decode(&plain); err != nil {
		return nil, err
	}
	names, known := []string(nil), true
	if w.hosts != nil {
		names, known = w.hosts()
		names = slices.Clone(names)
		slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	}
	var shares []domain.StorageShare
	if w.shares != nil {
		var read bool
		shares, read = w.shares()
		known = known && read
	}
	hideHosts(plain, names, known, shares)
	return plain, nil
}

// reasonOf are the fields of a failure's words that have a code: a member gets only the code. Its words are of the
// cluster and the store, and the screens say the code in words of their own.
var reasonOf = map[string]string{"statusMessage": "statusReason", "restoreError": "restoreReason", "revertError": "revertReason"}

func hideHosts(value any, names []string, known bool, shares []domain.StorageShare) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			hideHosts(item, names, known, shares)
		}
	case map[string]any:
		for words, code := range reasonOf {
			if code, ok := value[code].(string); ok && code != "" {
				if _, ok := value[words]; ok {
					value[words] = code
				}
			}
		}
		if source, ok := value["sourceUrl"].(string); ok && value["scope"] != "project" {
			value["sourceUrl"] = serverAndPath(source)
		}
		_, code := value["code"] // an error of this API, in its own words
		program, _ := value["messageFromProgram"].(bool)
		for key, item := range value {
			text, isText := item.(string)
			switch {
			case key == "nodeName":
				value[key] = ""
			case !isText:
				hideHosts(item, names, known, shares)
			case !clusterWords[key] || program && key == "message":
			case !known && !code && strings.Contains(text, " "): // a single word is a reason such as BackOff
				value[key] = wordsUnknown
			case code:
				value[key] = hideHostNames(hideShares(text, shares), names) // an address in it is one that the user gave
			default:
				value[key] = hideServers(hideHostNames(hideShares(hideStorage(shortAddresses(text)), shares), names))
			}
		}
	}
}

// Where Kubernetes names a host, for one that is not among the names, such as one that is gone.
var saysHost = []*regexp.Regexp{
	regexp.MustCompile(`(Successfully assigned \S+ to )\S+`),
	regexp.MustCompile(`(\b[Nn]ode(?:\(s\)|s)? )"[^"]+"`),
	regexp.MustCompile(`(\b[Nn]ode(?:\(s\)|s)? )'[^']+'`),
	regexp.MustCompile(`(\b[Nn]odes? )[a-z-]*[0-9.][a-z0-9.-]*[a-z0-9]\b`), // no word of theirs has a digit or a dot in it
	regexp.MustCompile(`(\bNode )[a-z0-9][a-z0-9-]*( (?:is|has|was|status|event)\b)`),
}

var domainAfterName = regexp.MustCompile(`^(?:\.[a-z0-9][a-z0-9-]*)+`)

// hideHostNames replaces names, the longest first, where they stand by themselves: not the kvm1 in kvm1-test.
func hideHostNames(text string, names []string) string {
	for _, name := range names {
		if name == "" {
			continue
		}
		var out strings.Builder
		rest, before := text, byte(' ')
		for {
			at := strings.Index(rest, name)
			if at < 0 {
				break
			}
			if at > 0 {
				before = rest[at-1]
			}
			end := at + len(name)
			if inName(before) || end < len(rest) && inName(rest[end]) {
				out.WriteString(rest[:at+1])
				before, rest = rest[at], rest[at+1:]
				continue
			}
			out.WriteString(rest[:at])
			out.WriteString(someHost)
			end += len(domainAfterName.FindString(rest[end:]))
			before, rest = name[len(name)-1], rest[end:]
		}
		out.WriteString(rest)
		text = out.String()
	}
	for _, says := range saysHost {
		text = says.ReplaceAllString(text, "${1}"+someHost+"${2}")
	}
	return text
}

func inName(c byte) bool {
	return c == '-' || c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
