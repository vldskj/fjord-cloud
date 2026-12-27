package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

const testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"

func TestKeyPairsAreOfWhoAsks(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	w := a.send("member", "POST", "/api/v1/key-pairs", `{"name":"web","publicKey":"`+testPublicKey+` minji@laptop"}`)
	var made struct{ Data domain.KeyPair }
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != 201 || made.Data.ID == "" || made.Data.PublicKey != testPublicKey+" web" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := audit.take(); len(got) != 1 || got[0].TargetID != made.Data.ID || got[0].TargetName != "web" || got[0].ProjectID != "" {
		t.Errorf("made: %+v", got)
	}
	path := "/api/v1/key-pairs/" + made.Data.ID
	for _, user := range []string{"outsider", "root"} {
		if w := a.send(user, "GET", "/api/v1/key-pairs", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"data":[]}` {
			t.Errorf("%s lists: %d %s", user, w.Code, w.Body)
		}
		theirs, none := a.send(user, "DELETE", path, ""), a.send(user, "DELETE", "/api/v1/key-pairs/key-none", "")
		if theirs.Code != 404 || none.Code != 404 || theirs.Body.String() != none.Body.String() {
			t.Errorf("%s deletes: %d %s, and one there is not: %d %s", user, theirs.Code, theirs.Body, none.Code, none.Body)
		}
		for _, e := range audit.take() {
			if e.TargetName != "" || e.ErrorCode != "KEY_PAIR_NOT_FOUND" {
				t.Errorf("the log tells %s's request the name: %+v", user, e)
			}
		}
	}
	if w := a.send("member", "GET", "/api/v1/key-pairs", ""); !strings.Contains(w.Body.String(), made.Data.ID) {
		t.Errorf("list: %s", w.Body)
	}
	if w := a.send("fresh", "GET", "/api/v1/key-pairs", ""); w.Code != 403 {
		t.Errorf("before the password is changed: %d", w.Code)
	}
	if w := a.send("", "GET", "/api/v1/key-pairs", ""); w.Code != 401 {
		t.Errorf("not logged in: %d", w.Code)
	}
	if w := a.send("member", "DELETE", path, ""); w.Code != 204 {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	if got := audit.take(); len(got) != 1 || got[0].TargetID != made.Data.ID || got[0].TargetName != "web" || len(audit.asked) != 0 {
		t.Errorf("deleted: %+v, asked %v", got, audit.asked)
	}
}

func TestKeyPairIsRefused(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for body, code := range map[string]string{
		`{"name":"a b","publicKey":"` + testPublicKey + `"}`:                                 "INVALID_KEY_PAIR_NAME",
		`{"name":"a","publicKey":"hello"}`:                                                   "INVALID_SSH_KEY",
		`{"name":"a","publicKey":""}`:                                                        "KEY_PAIR_ONE_KEY",
		`{"name":"a","publicKey":"` + testPublicKey + `\n` + testPublicKey + `"}`:            "KEY_PAIR_ONE_KEY",
		`{"name":"a","publicKey":"no-pty ` + testPublicKey + `"}`:                            "KEY_PAIR_OPTIONS",
		`{"name":"a","publicKey":"-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0\n-----END"}`: "PRIVATE_KEY_SENT",
		`{"name":"a","privateKey":"x","publicKey":"` + testPublicKey + `"}`:                  "INVALID_JSON",
	} {
		w := a.send("member", "POST", "/api/v1/key-pairs", body)
		logged, _ := json.Marshal(audit.take())
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"`+code+`"`) || strings.Contains(w.Body.String()+string(logged), "c2VjcmV0") {
			t.Errorf("%s: %d %s %s", body, w.Code, w.Body, logged)
		}
	}
	for err, code := range map[error]string{
		storepkg.ErrKeyPairNameTaken:              "KEY_PAIR_NAME_TAKEN",
		storepkg.KeyPairExistsError{Name: "mine"}: "KEY_PAIR_EXISTS",
		storepkg.ErrTooManyKeyPairs:               "TOO_MANY_KEY_PAIRS",
	} {
		a.store.keyPairErr = err
		if w := a.send("member", "POST", "/api/v1/key-pairs", `{"name":"a","publicKey":"`+testPublicKey+`"}`); w.Code != 409 || !strings.Contains(w.Body.String(), `"`+code+`"`) {
			t.Errorf("%v: %d %s", err, w.Code, w.Body)
		}
	}
	a.store.keyPairErr = storepkg.ErrNotFound
	if w := a.send("member", "POST", "/api/v1/key-pairs", `{"name":"a","publicKey":"`+testPublicKey+`"}`); w.Code != 401 || !strings.Contains(w.Body.String(), "LOGIN_REQUIRED") {
		t.Errorf("a user deleted meanwhile: %d %s", w.Code, w.Body)
	}
	a.store.keyPairErr = errors.New("away")
	if w := a.send("member", "GET", "/api/v1/key-pairs", ""); w.Code != 500 || strings.Contains(w.Body.String(), "away") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestCreateVMWithKeyPair(t *testing.T) {
	store, provisioner := &fakeCatalogStore{}, &recordingProvisioner{}
	a := newAccountTest(t, NewRouterWithProvisioner("test", store, provisioner), AccountOptions{})
	send := func(user, rest string) (int, string) {
		w := a.send(user, "POST", "/api/v1/projects/mine/vms", `{"name":"web","machineTypeId":"small","subnetId":"test-subnet",`+rest+`}`)
		return w.Code, w.Body.String()
	}
	for _, user := range []string{"member", "root"} {
		store.createInputs = nil
		if code, body := send(user, `"imageId":"i","cloudInit":{"keyPairId":"key-1"},"requestedBy":"outsider"`); len(store.createInputs) != 1 {
			t.Fatalf("%d %s", code, body)
		}
		if in := store.createInputs[0]; in.RequestedBy != user || in.CloudInit.KeyPairID != "key-1" {
			t.Errorf("%s: %+v", user, in)
		}
	}
	store.createInputs = nil
	for rest, want := range map[string]string{
		`"imageId":"i","cloudInit":{"keyPairId":"key-1","sshPublicKey":"` + testPublicKey + `"}`: "INVALID_VM_REQUEST",
		`"boot":{"iso":"i","osType":"linux"},"cloudInit":{"keyPairId":"key-1"}`:                  "KEY_PAIR_UNSUPPORTED",
	} {
		if code, body := send("member", rest); code != http.StatusBadRequest || !strings.Contains(body, want) || len(store.createInputs) != 0 {
			t.Errorf("%s: %d %s", rest, code, body)
		}
	}
	// Deleted while the VM is being made: nothing of the VM stays.
	provisioner.plans = nil
	code, body := send("member", `"imageId":"i","volumes":[{"name":"data","sizeGiB":1}],"cloudInit":{"keyPairId":"gone"}`)
	if v := provisioner.volumes; code != http.StatusBadRequest || !strings.Contains(body, "KEY_PAIR_NOT_FOUND") || len(v.created) != 1 || !slices.Equal(v.created, v.deleted) || len(provisioner.plans) != 0 {
		t.Errorf("a key pair that is gone: %d %s, volumes %+v", code, body, v)
	}
	for err, want := range map[error]string{storepkg.ErrKeyPairNotFound: "KEY_PAIR_NOT_FOUND", storepkg.ErrKeyPairUnsupported: "KEY_PAIR_UNSUPPORTED"} {
		store.quotaErr = err
		if code, body := send("member", `"imageId":"i","cloudInit":{"keyPairId":"key-1"}`); code != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%v: %d %s", err, code, body)
		}
	}
}
