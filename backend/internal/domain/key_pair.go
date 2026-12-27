package domain

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// KeyPair is the public half of an SSH key a user keeps to put in new VMs. The private half never comes here: the
// browser makes it, or the user had it before.
type KeyPair struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Type        string    `json:"type"` // as "ED25519" or "RSA 3072"
	Fingerprint string    `json:"fingerprint"`
	PublicKey   string    `json:"publicKey"`
	CreatedAt   time.Time `json:"createdAt"`
}

var (
	ErrKeyPairName    = errors.New("name must be letters, digits, -, _ or ., start with a letter or a digit, and be at most 63 characters")
	ErrKeyPairOneKey  = errors.New("a key pair has exactly one public key")
	ErrKeyPairOptions = errors.New("a key pair is a key without options")
	ErrKeyPairType    = errors.New("the key must be ed25519, ecdsa or rsa")
	ErrPrivateKey     = errors.New("this is a private key; send the public one")
)

// The name is also a file name, and the comment of the key in a VM.
var keyPairName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// ReadKeyPair reads a public key as it is typed or as the browser made it.
func ReadKeyPair(name, typed string) (KeyPair, error) {
	name = strings.TrimSpace(name)
	if !keyPairName.MatchString(name) {
		return KeyPair{}, ErrKeyPairName
	}
	if strings.Contains(typed, "PRIVATE KEY") {
		return KeyPair{}, ErrPrivateKey
	}
	lines, err := ParseSSHPublicKeys(typed)
	if err != nil {
		return KeyPair{}, err
	}
	if len(lines) != 1 {
		return KeyPair{}, ErrKeyPairOneKey
	}
	key, _, options, _, err := ssh.ParseAuthorizedKey([]byte(lines[0]))
	if err != nil {
		return KeyPair{}, SSHKeyLineError{1}
	}
	if len(options) > 0 {
		return KeyPair{}, ErrKeyPairOptions
	}
	kind := keyType(key)
	if kind == "" {
		return KeyPair{}, ErrKeyPairType
	}
	return KeyPair{
		Name: name, Type: kind, Fingerprint: ssh.FingerprintSHA256(key),
		PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " " + name,
	}, nil
}

// keyType is empty for what a VM would not take, as a certificate.
func keyType(key ssh.PublicKey) string {
	switch key.Type() {
	case ssh.KeyAlgoED25519:
		return "ED25519"
	case ssh.KeyAlgoSKED25519:
		return "ED25519-SK"
	case ssh.KeyAlgoSKECDSA256:
		return "ECDSA-SK"
	}
	if public, ok := key.(ssh.CryptoPublicKey); ok {
		switch public := public.CryptoPublicKey().(type) {
		case *rsa.PublicKey:
			return fmt.Sprintf("RSA %d", public.N.BitLen())
		case *ecdsa.PublicKey:
			return fmt.Sprintf("ECDSA %d", public.Curve.Params().BitSize)
		}
	}
	return ""
}
