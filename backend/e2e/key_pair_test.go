//go:build e2e

package e2e

import (
	"cmp"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestVMLogsInWithKeyPair: a VM made with a key pair lets its private key in over a floating IP, no other key, and still
// does when the key pair is deleted. FJORD_E2E_SSH_KEY is a private key file saved by the console, to try one the
// browser made; its key pair must be registered already, with FJORD_E2E_KEY_PAIR as its ID, and is not deleted.
// It needs an image with cloud-init, and takes the first there is: CirrOS runs user data only when it is a script, and
// takes no keys from it (cirros-dev/cirros@0.6.2:src/sbin/cirros-userdata).
func TestVMLogsInWithKeyPair(t *testing.T) {
	e := newEnv(t)
	var health struct {
		FloatingIPs bool `json:"floatingIps"`
		KeyPairs    bool `json:"keyPairs"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if !health.FloatingIPs || !health.KeyPairs {
		t.Skip("the cluster has no floating IP range, or the API no key pairs")
	}
	project, image, machineType := e.cloudInitImage(t)
	base := "/projects/" + project
	newKey := func() ssh.Signer {
		t.Helper()
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return signer
	}
	name := fmt.Sprintf("e2ekey%d", time.Now().UnixNano()%1000000)
	signer, keyPairID, ours := newKey(), os.Getenv("FJORD_E2E_KEY_PAIR"), false
	if file := os.Getenv("FJORD_E2E_SSH_KEY"); file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if signer, err = ssh.ParsePrivateKey(raw); err != nil {
			t.Fatal(err)
		}
	} else {
		var made struct {
			Data struct{ ID, Fingerprint string }
		}
		e.mustCall(t, http.MethodPost, "/key-pairs", map[string]string{"name": name, "publicKey": string(ssh.MarshalAuthorizedKey(signer.PublicKey()))}, http.StatusCreated, &made)
		keyPairID, ours = made.Data.ID, true
		t.Cleanup(func() { e.call(t, http.MethodDelete, "/key-pairs/"+keyPairID, nil, nil) })
		if made.Data.Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) {
			t.Errorf("fingerprint %s", made.Data.Fingerprint)
		}
	}

	subnet := e.someSubnet(t, project, "public")
	network := strings.TrimSuffix(subnet, "-a")
	id := project + "-" + name
	var group struct{ Data groupView }
	e.mustCall(t, http.MethodPost, base+"/security-groups", map[string]string{"name": name, "networkId": network}, http.StatusCreated, &group)
	e.mustCall(t, http.MethodPost, base+"/security-groups/"+group.Data.ID+"/rules", newRule(map[string]any{
		"direction": "inbound", "protocol": "tcp", "portMin": 22, "portMax": 22, "remoteCidr": "0.0.0.0/0"}), http.StatusCreated, nil)
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	t.Cleanup(func() { // before it is deleted
		if t.Failed() {
			e.logFirstBoot(t, base+"/vms/"+id)
		}
	})
	e.mustCall(t, http.MethodPost, base+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": machineType, "subnetId": subnet, "securityGroupIds": []string{group.Data.ID},
		"cloudInit": map[string]string{"username": keyUser, "keyPairId": keyPairID},
	}, http.StatusCreated, nil)
	var ip struct{ Data floatingIPView }
	e.mustCall(t, http.MethodPost, base+"/floating-ips", nil, http.StatusCreated, &ip)
	t.Cleanup(func() { e.releaseFloatingIP(t, base, ip.Data.ID) })
	e.waitRunning(t, project, id)
	eventually(t, time.Minute, "the vm to have an address", func() (bool, string) {
		code := e.call(t, http.MethodPut, base+"/floating-ips/"+ip.Data.ID+"/target", map[string]string{"type": "vm", "id": id}, nil)
		return code == http.StatusOK, fmt.Sprint(code)
	})

	login := func(key ssh.Signer) (string, error) {
		client, err := ssh.Dial("tcp", net.JoinHostPort(ip.Data.Address, "22"), &ssh.ClientConfig{
			User: keyUser, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
		if err != nil {
			return "", err
		}
		defer client.Close()
		session, err := client.NewSession()
		if err != nil {
			return "", err
		}
		defer session.Close()
		out, err := session.Output("whoami")
		return strings.TrimSpace(string(out)), err
	}
	eventually(t, 10*time.Minute, "a login with the key", func() (bool, string) {
		who, err := login(signer)
		return who == keyUser, fmt.Sprint(who, err)
	})
	if _, err := login(newKey()); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
		t.Errorf("another key: %v", err)
	}
	if ours {
		e.mustCall(t, http.MethodDelete, "/key-pairs/"+keyPairID, nil, http.StatusNoContent, nil)
		if who, err := login(signer); who != keyUser {
			t.Errorf("after the key pair is deleted: %q %v", who, err)
		}
	}
}

// keyUser is no image's own user, so cloud-init makes it, with the key.
const keyUser = "e2ekey"

// cloudInitImage finds a Linux image with cloud-init, a project that has it, and the smallest machine type it fits on.
func (e *env) cloudInitImage(t *testing.T) (project, image, machineType string) {
	t.Helper()
	type machine struct {
		ID                         string
		MemoryBytes, RootDiskBytes int64
	}
	var types struct{ Data []machine }
	e.mustCall(t, http.MethodGet, "/machine-types", nil, http.StatusOK, &types)
	slices.SortFunc(types.Data, func(a, b machine) int { return cmp.Compare(a.MemoryBytes, b.MemoryBytes) })
	for _, project := range []string{"platform", "data"} {
		var images struct {
			Data []struct {
				ID, OSType, Status, Format string
				MinRootDiskBytes           int64
			}
		}
		e.mustCall(t, http.MethodGet, "/projects/"+project+"/images", nil, http.StatusOK, &images)
		for _, i := range images.Data {
			if i.OSType != "linux" || i.Status != "Ready" || i.Format == "iso" || strings.Contains(strings.ToLower(i.ID), "cirros") {
				continue
			}
			for _, m := range types.Data {
				if m.RootDiskBytes >= i.MinRootDiskBytes {
					t.Logf("image %s of %s on machine type %s", i.ID, project, m.ID)
					return project, i.ID, m.ID
				}
			}
		}
	}
	t.Skip("there is no ready Linux image with cloud-init")
	return "", "", ""
}

// logFirstBoot logs what cloud-init said on a VM's serial console: how far it came, and which users got keys, by
// fingerprint.
func (e *env) logFirstBoot(t *testing.T, vm string) {
	t.Helper()
	var log struct {
		Data struct{ Log string }
	}
	code := e.call(t, http.MethodGet, vm+"/console/log", nil, &log)
	lines := strings.Split(log.Data.Log, "\n")
	t.Logf("boot log: %d, %d lines; what cloud-init said:", code, len(lines))
	for _, line := range lines {
		if said := strings.ToLower(line); strings.Contains(said, "cloud-init") || strings.Contains(said, "authorized") || strings.Contains(said, "login:") {
			t.Log(strings.TrimSpace(line))
		}
	}
}
