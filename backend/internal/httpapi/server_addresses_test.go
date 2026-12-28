package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestHideServers(t *testing.T) {
	for text, want := range map[string]string{
		`Get "https://10.96.0.1:443/api": dial tcp 10.96.0.1:443: refused`:  `Get "https://an internal address/api": dial tcp an internal address: refused`,
		"lookup nowhere.example on 10.96.0.10:53: no such host":             "lookup nowhere.example on an internal address: no such host",
		"read udp 10.244.0.7:40112->10.96.0.10:53: i/o timeout":             "read udp an internal address->an internal address: i/o timeout",
		"dial tcp [fd00::a]:53: refused":                                    "dial tcp an internal address: refused",
		"at 100.64.0.9, 169.254.1.1 and 127.0.0.1.":                         "at an internal address, an internal address and an internal address.",
		"pool 10.16.0.0/16 is full":                                         "pool an internal address is full",
		`Post "https://cdi-api.cdi.svc:443/validate?timeout=30s": refused`:  `Post "https://a service of the cluster/validate?timeout=30s": refused`,
		"dial a.b.svc.cluster.local.":                                       "dial a service of the cluster.",
		"mount -t nfs -o v4.1 192.168.7.9:/export/disks/pvc-1 /mnt: denied": "mount -t nfs -o v4.1 the storage /mnt: denied",
		"mount nas.example.com:/export: denied":                             "mount the storage: denied",

		// What a user gave, or may know, stays.
		`Get "https://images.example.com/a.img": dial tcp 203.0.113.7:443: refused`: `Get "https://images.example.com/a.img": dial tcp 203.0.113.7:443: refused`,
		"pull ghcr.io/acme/api:2.4.0, version 10.2.3":                               "pull ghcr.io/acme/api:2.4.0, version 10.2.3",
		"not found in PATH=/usr/bin:/bin":                                           "not found in PATH=/usr/bin:/bin",
		"virtual machine data-web still uses it":                                    "virtual machine data-web still uses it",
		"310.0.0.1 and 10.0.0.1.2 are no addresses":                                 "310.0.0.1 and 10.0.0.1.2 are no addresses",
		"": "",
	} {
		if got := hideServers(text); got != want {
			t.Errorf("%q:\n got %q\nwant %q", text, got, want)
		}
	}
}

// Members read what went wrong without where the servers behind it are. Admins read all of it, and what this API says
// of an address that the user gave stays.
func TestMembersDoNotLearnOfServers(t *testing.T) {
	const storage, dns = "192.168.7.9", "10.96.0.10"
	mount := "mount failed: " + storage + ":/export/pvc-1: denied"
	answer := map[string]any{"data": map[string]any{
		"privateIp": "10.0.0.5", "statusMessage": mount, "failureMessage": mount, "revertError": mount, "restoreError": mount,
		"growMessage": mount, "rootDiskGrowMessage": mount,
		"events": []domain.RuntimeEvent{{Reason: "Failed", Message: "lookup x on " + dns + ":53: no such host"}},
	}}
	router := chi.NewRouter()
	router.Get("/api/v1/projects/{projectID}/things", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, answer) })
	router.Get("/api/v1/projects/{projectID}/taken", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, "TAKEN", "10.0.0.5 is taken")
	})
	a := newAccountTest(t, router, AccountOptions{HostNames: func() ([]string, bool) { return []string{"kvm1", storage}, true }})

	body := a.send("member", "GET", "/api/v1/projects/mine/things", "").Body.String()
	if strings.Contains(body, storage) || strings.Contains(body, "/export") || strings.Contains(body, dns) ||
		strings.Count(body, "mount failed: the storage: denied") != 6 || !strings.Contains(body, `"privateIp":"10.0.0.5"`) {
		t.Errorf("as a member: %s", body)
	}
	if body := a.send("root", "GET", "/api/v1/projects/mine/things", "").Body.String(); strings.Count(body, storage) != 6 || !strings.Contains(body, dns) {
		t.Errorf("as an admin: %s", body)
	}
	if body := a.send("member", "GET", "/api/v1/projects/mine/taken", "").Body.String(); !strings.Contains(body, "10.0.0.5 is taken") {
		t.Errorf("an error of this API: %s", body)
	}
}
