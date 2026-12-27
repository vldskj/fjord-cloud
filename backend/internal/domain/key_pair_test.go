package domain

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// The fingerprints are what ssh-keygen -lf says of these keys.
const (
	edPublic = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	edPrint  = "SHA256:ZkAslGjFiUHdGf/WUL8rQvkib4PTvQatUV0OUQSncCA"
)

func publicKeyOf(t *testing.T, key any) string {
	t.Helper()
	public, err := ssh.NewPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public)))
}

func TestReadKeyPair(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ typed, kind, key string }{
		"ed25519":           {edPublic, "ED25519", edPublic},
		"with a comment":    {"\n" + edPublic + " minji@laptop \r\n", "ED25519", edPublic},
		"below a comment":   {"# mine\n" + edPublic, "ED25519", edPublic},
		"broken by a shell": {edPublic[:40] + "\n" + edPublic[40:], "ED25519", edPublic},
		"rsa":               {publicKeyOf(t, &rsaKey.PublicKey), "RSA 2048", publicKeyOf(t, &rsaKey.PublicKey)},
		"ecdsa":             {publicKeyOf(t, &ecKey.PublicKey), "ECDSA 256", publicKeyOf(t, &ecKey.PublicKey)},
	} {
		got, err := ReadKeyPair("web.key-1", c.typed)
		if err != nil || got.Name != "web.key-1" || got.Type != c.kind || got.PublicKey != c.key+" web.key-1" {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	if got, _ := ReadKeyPair("a", edPublic); got.Fingerprint != edPrint {
		t.Errorf("fingerprint %s", got.Fingerprint)
	}
}

func TestReadKeyPairRefuses(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &ssh.Certificate{Key: key, CertType: ssh.UserCert, ValidPrincipals: []string{"minji"}, ValidBefore: ssh.CertTimeInfinity}
	if err := certificate.SignCert(rand.Reader, signer); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		name, typed string
		want        error
	}{
		"two keys":      {"a", edPublic + "\n" + edPublic, ErrKeyPairOneKey},
		"none":          {"a", " \n# only a comment\n", ErrKeyPairOneKey},
		"options":       {"a", `from="10.0.0.0/8" ` + edPublic, ErrKeyPairOptions},
		"a private key": {"a", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEA\n-----END OPENSSH PRIVATE KEY-----", ErrPrivateKey},
		"a certificate": {"a", string(ssh.MarshalAuthorizedKey(certificate)), ErrKeyPairType},
		"no name":       {"", edPublic, ErrKeyPairName},
		"a space":       {"my key", edPublic, ErrKeyPairName},
		"a slash":       {"../a", edPublic, ErrKeyPairName},
		"a dot first":   {".ssh", edPublic, ErrKeyPairName},
		"too long":      {strings.Repeat("a", 64), edPublic, ErrKeyPairName},
	} {
		if _, err := ReadKeyPair(c.name, c.typed); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	var line SSHKeyLineError
	if _, err := ReadKeyPair("a", "hello"); !errors.As(err, &line) {
		t.Errorf("not a key: %v", err)
	}
}
