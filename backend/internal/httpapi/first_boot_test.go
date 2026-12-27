package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// firstBootUserData is the user data the VM of the last plan gets, as the cluster would be given it; "" without any.
func firstBootUserData(t *testing.T, prov *recordingProvisioner) string {
	t.Helper()
	if len(prov.plans) == 0 {
		t.Fatal("no VM was provisioned")
	}
	secret := kubevirt.BuildResources("fjord-vms", "kvirt", prov.plans[len(prov.plans)-1]).FirstBoot
	if secret == nil {
		return ""
	}
	return secret["stringData"].(map[string]any)["userdata"].(string)
}

// From the request the screen sends to the Secret the cluster gets, through the real store: a VM made with the login
// fields left empty gets user data that leaves the image's accounts alone, and a Windows image, which has no
// cloud-init, gets none. A request with no cloudInit at all gets none either, unless it mounts new volumes.
func TestEmptyLoginFieldsReachTheFirstBoot(t *testing.T) {
	databaseURL := os.Getenv("FJORD_STORE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("FJORD_STORE_TEST_DATABASE_URL is required")
	}
	db, err := storepkg.NewPostgres(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	ctx := context.Background()
	size := int64(1 << 30)
	win, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: fmt.Sprintf("win-%d", time.Now().UnixNano()%1e6), OSType: "windows",
		SourceURL: "https://example.com/win.qcow2", Format: domain.ImageFormatDisk, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteImage(context.Background(), "platform", win.ID, win.CreatedAt) })
	if ok, err := db.SetImageCacheState(ctx, win.ID, win.CacheStatus, domain.ImageCacheState{CacheVolume: domain.ImageCacheVolumeName(win.ID),
		CacheStatus: domain.ImageCacheReady, Status: "Ready"}); err != nil || !ok {
		t.Fatalf("windows image ready: %v %v", ok, err)
	}
	// Deleted after the VMs: cleanups run last first.
	network, err := db.CreateNetwork(ctx, "platform", fmt.Sprintf("fb-%d", time.Now().UnixNano()%1e6), "10.41.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DeleteNetwork(context.Background(), "platform", network.ID, nil) })
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "a", "10.41.1.0/24", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DeleteSubnet(context.Background(), "platform", subnet.ID, nil) })
	prov := &recordingProvisioner{}
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: db, Provisioner: prov, VolumeStateReader: fakeVolumeStates{}})
	n := time.Now().UnixNano() % 1e6
	for _, c := range []struct {
		image, extra string
		want         string // in the user data; "" for none
	}{
		{"platform-cirros", `"cloudInit":{}`, "users: []\nssh_pwauth: null\n"},
		{"platform-cirros", `"cloudInit":{"username":"","password":"","sshPublicKey":""}`, "users: []\nssh_pwauth: null\n"},
		{"platform-cirros", `"cloudInit":{"password":"pw"}`, "name: cloudia"},
		{"platform-cirros", `"cloudInit":{},"mountVolumes":true,"volumes":[{"name":"VOLUME","sizeGiB":1}]`, "/mnt/"},
		{win.ID, `"cloudInit":{}`, ""},
		{"platform-cirros", `"cloudInit":null`, ""},
	} {
		n++
		name := fmt.Sprintf("fb-%d", n)
		extra := strings.ReplaceAll(c.extra, "VOLUME", name+"-data")
		body := fmt.Sprintf(`{"name":%q,"imageId":%q,"machineTypeId":"small","subnetId":%q,%s}`, name, c.image, subnet.ID, extra)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", strings.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
		t.Cleanup(func() {
			ctx := context.Background()
			volumes, _ := db.ListVolumesOfVM(ctx, "platform", "platform-"+name)
			if err := db.DeleteVirtualMachine(ctx, "platform", "platform-"+name); err != nil {
				t.Logf("delete VM %s: %v", name, err)
			}
			for _, v := range volumes {
				if err := db.DeleteVolume(ctx, "platform", v.ID, func(domain.Volume) error { return nil }); err != nil {
					t.Logf("delete volume %s: %v", v.ID, err)
				}
			}
		})
		got := firstBootUserData(t, prov)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: user data\n%s\nwant %q", body, got, c.want)
		}
	}
}
