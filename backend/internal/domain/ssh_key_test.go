package domain

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Keys made for this test. Nobody has their private halves.
const (
	edKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	edKey2 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICAhIiMkJSYnKCkqKywtLi8wMTIzNDU2Nzg5Ojs8PT4/"
)

func TestParseSSHPublicKeys(t *testing.T) {
	half := len(edKey) - 20
	options := `from="10.0.0.0/8",no-pty `
	for name, x := range map[string]struct {
		typed string
		want  []string
		line  int // of the error
	}{
		"nothing":                    {" \n\n", nil, 0},
		"one":                        {"  " + edKey + " me@home \n", []string{edKey + " me@home"}, 0},
		"without a comment":          {edKey, []string{edKey}, 0},
		"a comment like YAML":        {edKey + " work: laptop #2 한글", []string{edKey + " work: laptop #2 한글"}, 0},
		"options":                    {options + edKey + " me", []string{options + edKey + " me"}, 0},
		"one per line":               {edKey + " a\r\n\r\n" + options + edKey2 + "\r\n", []string{edKey + " a", options + edKey2}, 0},
		"old line ends":              {edKey + "\r" + edKey2, []string{edKey, edKey2}, 0},
		"notes":                      {"# laptop\n" + edKey + "\n  # phone\n" + edKey2, []string{edKey, edKey2}, 0},
		"wrapped":                    {edKey[:30] + "\n" + edKey[30:half] + "\n" + edKey[half:] + " me@home", []string{edKey + " me@home"}, 0},
		"wrapped with options":       {options + edKey[:half] + "\n" + edKey[half:], []string{options + edKey}, 0},
		"wrapped in the options":     {`from="10.0.0.0/8",no-` + "\npty " + edKey, []string{options + edKey}, 0},
		"wrapped in the comment":     {edKey + " me@\nhome", []string{edKey + " me@home"}, 0},
		"a byte order mark":          {"\ufeff" + edKey, []string{edKey}, 0},
		"options on their own line":  {strings.TrimSpace(options) + "\n" + edKey, nil, 1},
		"an option on its own line":  {"no-pty\n" + edKey, nil, 1},
		"options, then after a key":  {edKey2 + "\n" + strings.TrimSpace(options) + "\n" + edKey, nil, 2},
		"broken between words":       {strings.ReplaceAll(edKey+" me", " ", "\n"), nil, 1},
		"two, one of them wrapped":   {edKey2 + "\n" + edKey[:half] + "\n" + edKey[half:], nil, 2},
		"a comment on its own line":  {edKey + "\nme@home", nil, 2},
		"counts the lines left out":  {"# note\n\n" + edKey + "\nhello", nil, 4},
		"more settings":              {edKey + " a\n\nruncmd:\n  - reboot\n" + edKey2, nil, 3},
		"SSH2":                       {"---- BEGIN SSH2 PUBLIC KEY ----\nComment: \"me\"\n" + strings.Fields(edKey)[1] + "\n---- END SSH2 PUBLIC KEY ----", nil, 1},
		"a private key":              {"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaA==\n-----END OPENSSH PRIVATE KEY-----", nil, 1},
		"cut off":                    {edKey[:half], nil, 1},
		"of another type than named": {strings.Replace(edKey, "ssh-ed25519", "ssh-rsa", 1), nil, 1},
	} {
		got, err := ParseSSHPublicKeys(x.typed)
		var bad SSHKeyLineError
		errors.As(err, &bad)
		if !reflect.DeepEqual(got, x.want) || bad.Line != x.line || (err != nil) != (x.line != 0) {
			t.Errorf("%s: %q, %v; want %q, line %d", name, got, err, x.want, x.line)
		}
	}
}
