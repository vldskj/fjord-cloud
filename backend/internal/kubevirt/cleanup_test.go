package kubevirt

import (
	"bytes"
	"context"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/cleanup"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func captureLog(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

func wantLogged(t *testing.T, out *bytes.Buffer, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if n := strings.Count(out.String(), want); n != 1 {
			t.Errorf("%q is logged %d times in:\n%s", want, n, out)
		}
	}
}

func cleanupClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "events"}:                                        "EventList",
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
		{Version: "v1", Resource: "persistentvolumeclaims"}:                        "PersistentVolumeClaimList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
		{Group: "batch", Version: "v1", Resource: "cronjobs"}:                      "CronJobList",
	}, objects...)
}

func TestCleanupOffKeepsImagesTheDatabaseDoesNotKnow(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	finished := uploadImage("p-finished", "Uploading", domain.ImageCacheImporting, old)
	broken := uploadImage("p-broken", "Uploading", domain.ImageCacheImporting, old)
	again := uploadImage("p-again", "Importing", domain.ImageCacheImporting, old)
	waiting := uploadImage("p-waiting", "Importing", domain.ImageCachePending, old)
	volume := func(name, source, phase string) *unstructured.Unstructured {
		return cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", name, "uid-"+name, source, map[string]any{"phase": phase})
	}
	objects := []runtime.Object{
		volume("image-p-unknown", "upload:p-unknown:1", "Succeeded"),
		volume(finished.CacheVolume, imageSourceKey(finished), "Succeeded"),
		volume(broken.CacheVolume, imageSourceKey(broken), "UploadReady"),
		volume(again.CacheVolume, "upload:p-again:1", "Succeeded"),
		volume(waiting.CacheVolume, "upload:p-waiting:1", "Succeeded"),
	}
	run := func(s *cleanup.Switch) (*fakeImageCacheStore, []string) {
		store, applier := &fakeImageCacheStore{images: []domain.Image{finished, broken, again, waiting}}, &recordingApplier{}
		cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", cleanupClient(objects...)), store, fakeSnapshotSource{}).
			WithUploads(fakeUploads{}, time.Now()).WithCleanup(s)
		for range 2 {
			if err := cache.ReconcileOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		var deleted []string
		for _, r := range applier.deletedResources {
			deleted = append(deleted, r["metadata"].(map[string]any)["name"].(string))
		}
		return store, deleted
	}

	out := captureLog(t)
	store, deleted := run(cleanup.Off())
	if len(deleted) != 0 || len(store.failedUploads) != 0 {
		t.Errorf("deleted %v, failed %v", deleted, store.failedUploads)
	}
	wantLogged(t, out, "image data image-p-unknown", "upload of image p-broken", "data of image p-again", "data of image p-waiting")
	if strings.Contains(out.String(), "p-finished") {
		t.Errorf("an upload that finished is reported:\n%s", out)
	}

	_, deleted = run(nil)
	for _, name := range []string{"image-p-unknown", finished.CacheVolume, broken.CacheVolume, again.CacheVolume, waiting.CacheVolume} {
		if !strings.Contains(strings.Join(deleted, " "), name) {
			t.Errorf("%s was not deleted: %v", name, deleted)
		}
	}
}

func TestCleanupOffKeepsNetworkThingsTheDatabaseDoesNotKnow(t *testing.T) {
	applier := &recordingApplier{securityGroups: []string{"fjord-sg-new"}, floatingIPs: []string{"fjord-fip-new"}}
	p := NewNetworkProvisioner("fjord-vms", "external", applier)
	p.UseCleanup(cleanup.Off())
	out := captureLog(t)
	for range 2 {
		if err := p.SyncSecurityGroups(context.Background(), func(context.Context) ([]domain.SecurityGroupDetail, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
		if err := p.SyncFloatingIPs(context.Background(), func(context.Context) ([]domain.FloatingIPNetwork, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if len(applier.deletedResources) != 0 {
		t.Errorf("deleted %v", applier.deletedResources)
	}
	wantLogged(t, out, "security group fjord-sg-new", "floating ip fjord-fip-new")
}

func TestCleanupOffKeepsDisksTheDatabaseDoesNotName(t *testing.T) {
	disk := func(name string, labels map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
			"metadata": map[string]any{"name": name, "namespace": "fjord-vms", "labels": labels}, "status": map[string]any{"phase": "Succeeded"}}}
	}
	client := cleanupClient(disk("v-volume-r1", map[string]any{"fjord-cloud.io/volume": volumeHash("v")}), disk("p-vm-rootdisk-r1", nil))
	read := func(s *cleanup.Switch) ([]int, []int) {
		r := NewStatusReader("fjord-vms", "kv", client)
		r.UseCleanup(s)
		volumes, err := r.VolumeStates(context.Background(), []domain.Volume{{ID: "v", ProjectID: "p", Name: "data"}})
		if err != nil {
			t.Fatal(err)
		}
		vms, err := r.RootDiskStates(context.Background(), []domain.VirtualMachine{{ID: "p-vm", ProjectID: "p"}})
		if err != nil {
			t.Fatal(err)
		}
		return volumes["v"].StaleDisks, vms["p-vm"].StaleDisks
	}
	if v, vm := read(nil); !reflect.DeepEqual(v, []int{1}) || !reflect.DeepEqual(vm, []int{1}) {
		t.Fatalf("stale %v %v", v, vm)
	}
	out := captureLog(t)
	if v, vm := read(cleanup.Off()); len(v)+len(vm) != 0 {
		t.Errorf("stale %v %v", v, vm)
	}
	// Nor does a revert end, which would delete the disk from before it, or the new one if that failed.
	for phase, want := range map[string]string{"Succeeded": RevertSucceeded, "Failed": RevertFailed} {
		volume, root := disk("w-volume-r1", map[string]any{"fjord-cloud.io/volume": volumeHash("w")}), disk("p-w-rootdisk-r1", nil)
		volume.Object["status"], root.Object["status"] = map[string]any{"phase": phase}, map[string]any{"phase": phase}
		for _, off := range []bool{false, true} {
			r := NewStatusReader("fjord-vms", "kv", cleanupClient(volume, root))
			expected := want
			if off {
				r.UseCleanup(cleanup.Off())
				expected = ""
			}
			volumes, err := r.VolumeStates(context.Background(), []domain.Volume{{ID: "w", RevertingTo: "s", RevertDisk: 1}})
			if err != nil {
				t.Fatal(err)
			}
			vms, err := r.RootDiskStates(context.Background(), []domain.VirtualMachine{{ID: "p-w", RevertingTo: "s", RevertDisk: 1}})
			if err != nil {
				t.Fatal(err)
			}
			if volumes["w"].Revert != expected || volumes["w"].Status != VolumeReverting || vms["p-w"].Revert != expected {
				t.Errorf("%s, off %v: %+v %+v", phase, off, volumes["w"], vms["p-w"])
			}
		}
	}
	wantLogged(t, out, "disk v-volume-r1 of volume v (data in project p), which has disk 0", "root disk p-vm-rootdisk-r1 of VM p-vm, which has disk 0")
}

func TestPreflightTellsOfBackupsAndCleanup(t *testing.T) {
	job := func(status map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "CronJob",
			"metadata": map[string]any{"name": "backup", "namespace": "sys"}, "status": status}}
	}
	for name, c := range map[string]struct {
		object *unstructured.Unstructured
		status string
	}{
		"recent":  {job(map[string]any{"lastSuccessfulTime": time.Now().Add(-6 * time.Hour).UTC().Format(time.RFC3339)}), "OK"},
		"old":     {job(map[string]any{"lastSuccessfulTime": time.Now().Add(-14 * time.Hour).UTC().Format(time.RFC3339)}), "Warning"},
		"never":   {job(map[string]any{}), "Warning"},
		"missing": {job(nil), "Warning"},
	} {
		r := NewStatusReader("fjord-vms", "kv", cleanupClient(c.object))
		r.UseBackups("sys/backup")
		if name == "missing" {
			r.UseBackups("sys/another")
		}
		if got := r.backupCheck(context.Background()); got.Status != c.status || got.Message == "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
