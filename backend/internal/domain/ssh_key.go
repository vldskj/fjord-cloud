package domain

import (
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
)

// SSHKeyLineError is the line, counted from 1, of what was typed as SSH public keys that cannot be read as one.
type SSHKeyLineError struct{ Line int }

func (e SSHKeyLineError) Error() string {
	return fmt.Sprintf("line %d is not an SSH public key", e.Line)
}

// sshKeyStart finds the type and the beginning of a key. Options may come before it.
var sshKeyStart = regexp.MustCompile(`(^|\s)(ssh-|ecdsa-|sk-)\S+\s+AAAA`)

// ParseSSHPublicKeys returns the keys that were typed as in an authorized_keys file, one per line. The lines may also
// be a single key: a terminal wraps a long one, and copying it from there breaks it. Nothing is guessed beyond that,
// as a key that lost its options would let in more than was meant.
func ParseSSHPublicKeys(typed string) ([]string, error) {
	typed = strings.TrimPrefix(typed, "\ufeff") // some editors begin a file with it
	typed = strings.ReplaceAll(strings.ReplaceAll(typed, "\r\n", "\n"), "\r", "\n")
	isKey := func(line string) bool {
		_, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		return err == nil
	}
	var lines []string
	bad, starts := 0, 0
	for i, line := range strings.Split(typed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
		if bad == 0 && !isKey(line) {
			bad = i + 1
		}
		if sshKeyStart.MatchString(line) {
			starts++
		}
	}
	if bad == 0 {
		return lines, nil
	}
	if one := strings.Join(lines, ""); starts == 1 && isKey(one) {
		return []string{one}, nil
	}
	return nil, SSHKeyLineError{bad}
}
