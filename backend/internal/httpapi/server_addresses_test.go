package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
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

// What is known of the storage is hidden however it is written.
func TestHideStorageServers(t *testing.T) {
	servers := []domain.StorageShare{{Server: "nas", Share: "/export/disks"}, {Server: "192.168.7.9", Share: "/"}, {Server: "fd00::9", Share: "/v6"}, {Server: "files", Share: "/data"}}
	for text, want := range map[string]string{
		"mount nas:/export/disks/pvc-1: denied":              "mount the storage: denied",
		"volume nas#export/disks#pvc-1## is not there":       "volume the storage is not there",
		"dial tcp: lookup nas: no such host":                 "dial tcp: lookup the storage: no such host",
		"cannot open (/export/disks/pvc-1), nas,NAS.":        "cannot open (the storage), the storage,the storage.",
		"mount [fd00::9]:/v6/a and fd00::9#v6#a":             "mount the storage and the storage",
		"192.168.7.9: refused, 192.168.7.90 is another":      "the storage: refused, 192.168.7.90 is another",
		"nas-1, my-nas, my/export/disks and /export/disks-2": "nas-1, my-nas, my/export/disks and /export/disks-2",
		"/data/run.sh, /data and files:/data/pvc-1":          "/data/run.sh, /data and the storage",
		"~/export/disks, ./export/disks, /export/disks/":     "~/export/disks, ./export/disks, the storage",
		"path=/export/disks:rw \"/export/disks/a\"":          "path=the storage \"the storage\"",
		"/ and /v60": "/ and /v60",
	} {
		if got := hideShares(text, servers); got != want {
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
	router.Get("/api/v1/projects/{projectID}/busy", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, "BUSY", "it is not there: mount nas:/export: denied")
	})
	router.Get("/api/v1/projects/{projectID}/ended", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, domain.Container{Message: "no answer from 10.0.0.5:5432 on kvm1", MessageFromProgram: true})
	})
	a := newAccountTest(t, router, AccountOptions{HostNames: func() ([]string, bool) { return []string{"kvm1", storage}, true },
		StorageShares: func() ([]domain.StorageShare, bool) {
			return []domain.StorageShare{{Server: "nas", Share: "/export"}}, true
		}})
	if body := a.send("member", "GET", "/api/v1/projects/mine/busy", "").Body.String(); !strings.Contains(body, "it is not there: mount the storage: denied") {
		t.Errorf("an error of this API with the storage in it: %s", body)
	}
	// What a user's own program wrote is theirs to read.
	if body := a.send("member", "GET", "/api/v1/projects/mine/ended", "").Body.String(); !strings.Contains(body, "no answer from 10.0.0.5:5432 on kvm1") {
		t.Errorf("a program's own words: %s", body)
	}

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

// An error of this API may repeat what the cluster says only without where its servers are.
func TestABusyVolumeHidesServers(t *testing.T) {
	e := newVolumeEnv()
	e.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data"}}
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeDetaching, Message: "mount 192.168.7.9:/export/a at 10.96.0.1: denied"}
	code, body := e.do(t, http.MethodDelete, "/volumes/platform-data", "")
	if text := fmt.Sprint(body); code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" || !strings.Contains(text, "mount the storage at an internal address: denied") {
		t.Errorf("%d %v", code, body)
	}
}

// The cluster's words go into an error through hideServers.
func TestErrorsRepeatTheClusterOnlyWithoutServers(t *testing.T) {
	words := regexp.MustCompile(`\+\s*\(?\w+(\.\w+)*\.(Message|StatusMessage|FailureMessage|RevertError|RestoreError|GrowMessage|RootDiskGrowMessage)\b`)
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(text), "\n") {
			if words.MatchString(line) {
				t.Errorf("%s:%d puts the cluster's words into a text without hideServers: %s", file, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// Until it is known where the disks are kept, and what the hosts are called, a sentence of the cluster is not shown.
func TestTheClustersWordsWaitForWhatToHide(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/api/v1/projects/{projectID}/state", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"message": "lookup nas: no such host", "reason": "BackOff"})
	})
	for _, c := range []struct{ hosts, shares, shown bool }{{true, true, true}, {true, false, false}, {false, true, false}} {
		a := newAccountTest(t, router, AccountOptions{HostNames: func() ([]string, bool) { return nil, c.hosts },
			StorageShares: func() ([]domain.StorageShare, bool) { return nil, c.shares }})
		body := a.send("member", "GET", "/api/v1/projects/mine/state", "").Body.String()
		if strings.Contains(body, "lookup nas") != c.shown || !strings.Contains(body, "BackOff") {
			t.Errorf("%+v: %s", c, body)
		}
	}
}
