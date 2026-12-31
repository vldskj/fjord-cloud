package kubevirt

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var snapshotGVR = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}

func testSnapshot() domain.Snapshot {
	return domain.Snapshot{ID: "platform-snap-01-abc123", ProjectID: "platform", Name: "snap-01", VolumeID: "platform-data-01-def456", SizeBytes: 1 << 30}
}

func TestBuildVolumeSnapshot(t *testing.T) {
	s := testSnapshot()
	obj := BuildVolumeSnapshot("fjord-vms", "csi-nfs-snapclass", s)
	if obj["apiVersion"] != "snapshot.storage.k8s.io/v1" || obj["kind"] != "VolumeSnapshot" {
		t.Fatalf("kind %v %v", obj["apiVersion"], obj["kind"])
	}
	meta := obj["metadata"].(map[string]any)
	if meta["name"] != "platform-snap-01-abc123-snapshot" || meta["namespace"] != "fjord-vms" {
		t.Fatalf("metadata %#v", meta)
	}
	labels := meta["labels"].(map[string]any)
	if labels["fjord-cloud.io/snapshot"] != volumeHash(s.ID) || labels["fjord-cloud.io/project"] != "platform" || len(labels["fjord-cloud.io/snapshot"].(string)) != 12 {
		t.Fatalf("labels %#v", labels)
	}
	if meta["annotations"].(map[string]any)["fjord-cloud.io/snapshot-id"] != s.ID {
		t.Fatalf("annotations %#v", meta["annotations"])
	}
	spec := obj["spec"].(map[string]any)
	if spec["volumeSnapshotClassName"] != "csi-nfs-snapclass" {
		t.Fatalf("class %#v", spec)
	}
	if spec["source"].(map[string]any)["persistentVolumeClaimName"] != "platform-data-01-def456-volume" {
		t.Fatalf("source %#v", spec["source"])
	}
	// No class configured: the field is left out so the cluster's default class is used.
	if _, ok := BuildVolumeSnapshot("fjord-vms", "", s)["spec"].(map[string]any)["volumeSnapshotClassName"]; ok {
		t.Fatal("empty class should leave volumeSnapshotClassName out")
	}
}

func TestBuildVolumeDataVolumeFromSnapshot(t *testing.T) {
	v := domain.Volume{ID: "platform-restored-111111", ProjectID: "platform", SizeBytes: 1 << 30, SourceSnapshotID: "platform-snap-01-abc123"}
	dv := BuildVolumeDataVolume("fjord-vms", "kvirt", "", v)
	source := dv["spec"].(map[string]any)["source"].(map[string]any)
	snap, ok := source["snapshot"].(map[string]any)
	if !ok || len(source) != 1 || snap["namespace"] != "fjord-vms" || snap["name"] != "platform-snap-01-abc123-snapshot" {
		t.Fatalf("source %#v", source)
	}
	if got := dv["spec"].(map[string]any)["storage"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["storage"]; got != "1Gi" {
		t.Fatalf("size %v", got)
	}
}

func TestProvisionerSnapshotLifecycle(t *testing.T) {
	applier := &recordingApplier{}
	p := NewProvisioner("fjord-vms", "kvirt", applier)
	p.SetSnapshotClass("csi-nfs-snapclass")
	s := testSnapshot()
	if err := p.CreateSnapshot(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(applier.resources) != 1 || applier.resources[0]["kind"] != "VolumeSnapshot" ||
		applier.resources[0]["spec"].(map[string]any)["volumeSnapshotClassName"] != "csi-nfs-snapclass" {
		t.Fatalf("applied %#v", applier.resources)
	}
	if err := p.DeleteSnapshot(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(applier.deletedResources) != 1 || applier.deletedResources[0]["kind"] != "VolumeSnapshot" {
		t.Fatalf("deleted %#v", applier.deletedResources)
	}
}

func TestDynamicApplierKnowsVolumeSnapshots(t *testing.T) {
	gvr, namespaced, err := resourceMapping(BuildVolumeSnapshot("fjord-vms", "", testSnapshot()))
	if err != nil || gvr != snapshotGVR || !namespaced {
		t.Fatalf("got %v %v %v", gvr, namespaced, err)
	}
}

func snapshotObject(s domain.Snapshot, status map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: BuildVolumeSnapshot("fjord-vms", "", s)}
	if status != nil {
		obj.Object["status"] = status
	}
	return obj
}

func TestSnapshotStateTable(t *testing.T) {
	s := testSnapshot()
	cases := []struct {
		name   string
		obj    *unstructured.Unstructured
		status string
		msg    string
		stored int64
	}{
		{"missing", nil, SnapshotMissing, "", 0},
		{"no status yet", snapshotObject(s, nil), SnapshotCreating, "", 0},
		{"copying", snapshotObject(s, map[string]any{"readyToUse": false}), SnapshotCreating, "", 0},
		{"ready", snapshotObject(s, map[string]any{"readyToUse": true, "restoreSize": "1083514641"}), SnapshotReady, "", 1083514641},
		{"ready, size in units", snapshotObject(s, map[string]any{"readyToUse": true, "restoreSize": "1Gi"}), SnapshotReady, "", 1 << 30},
		{"failed", snapshotObject(s, map[string]any{"readyToUse": false, "error": map[string]any{"message": "tar failed"}}), SnapshotFailed, "tar failed", 0},
	}
	for _, tc := range cases {
		got := snapshotState(tc.obj)
		if got.Status != tc.status || got.Message != tc.msg || got.StoredBytes != tc.stored {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
}

func TestSnapshotStatesListsOnce(t *testing.T) {
	a, b := testSnapshot(), testSnapshot()
	b.ID = "platform-snap-02-fff000"
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		snapshotGVR: "VolumeSnapshotList",
	}, snapshotObject(a, map[string]any{"readyToUse": true, "restoreSize": "100"}))
	r := NewStatusReader("fjord-vms", "kvirt", client)
	states, err := r.SnapshotStates(context.Background(), []domain.Snapshot{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if states[a.ID].Status != SnapshotReady || states[a.ID].StoredBytes != 100 || states[b.ID].Status != SnapshotMissing {
		t.Fatalf("states %+v", states)
	}
	lists := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "list" {
			lists++
			if sel := action.(k8stesting.ListAction).GetListRestrictions().Labels.String(); !strings.Contains(sel, "fjord-cloud.io/snapshot") {
				t.Fatalf("selector %q", sel)
			}
		}
	}
	if lists != 1 {
		t.Fatalf("expected one list, got %d", lists)
	}
}

func vmObject(name, runStrategy string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		"spec":     map[string]any{"runStrategy": runStrategy},
	}}
}

// withStatus is a VM as KubeVirt's controller left it: the run strategy it last acted on (none before it first made
// a VMI) and what it printed.
func withStatus(vm *unstructured.Unstructured, runStrategy, printable string) *unstructured.Unstructured {
	status := map[string]any{"printableStatus": printable}
	if runStrategy != "" {
		status["runStrategy"] = runStrategy
	}
	vm.Object["status"] = status
	return vm
}

func TestVirtualMachineHalted(t *testing.T) {
	asked := vmObject("vm-a", "Halted")
	if err := unstructured.SetNestedSlice(asked.Object, []any{map[string]any{"action": "Start"}}, "status", "stateChangeRequests"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		objects []runtime.Object
		want    bool
	}{
		{"halted, no VMI", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "Halted", "Stopped")}, true},
		// KubeVirt may still be making a VMI under the strategy it acted on last: not halted until it acts on Halted.
		{"halted, the stop not acted on yet", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "Always", "Starting")}, false},
		{"halted, the stop not acted on, said stopped", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "Always", "Stopped")}, false},
		// Before its first VMI the controller keeps no run strategy: what it printed tells whether it means to start it.
		{"never started", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "", "Stopped")}, true},
		{"never started, disks being made", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "", "Provisioning")}, true},
		{"never started, a disk failed", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "", "DataVolumeError")}, true},
		{"never started, its disk not made yet", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "", "ErrorPvcNotFound")}, true},
		{"its first start under way", []runtime.Object{withStatus(vmObject("vm-a", "Halted"), "", "Starting")}, false},
		{"not looked at by KubeVirt yet", []runtime.Object{vmObject("vm-a", "Halted")}, false},
		{"halted, but KubeVirt is about to start it", []runtime.Object{asked}, false},
		{"always, VMI gone for a moment", []runtime.Object{vmObject("vm-a", "Always")}, false},
		{"halted but still shutting down", []runtime.Object{vmObject("vm-a", "Halted"), vmiObject("vm-a", nil)}, false},
		{"running", []runtime.Object{vmObject("vm-a", "Always"), vmiObject("vm-a", nil)}, false},
		{"not in the cluster", nil, true},
	}
	for _, tc := range cases {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), tc.objects...)
		got, err := NewStatusReader("fjord-vms", "kvirt", client).VirtualMachineHalted(context.Background(), "vm-a")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestSnapshotsSupported(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{snapshotGVR: "VolumeSnapshotList"})
	if ok, err := NewStatusReader("fjord-vms", "kvirt", client).SnapshotsSupported(context.Background()); err != nil || !ok {
		t.Fatalf("installed: %v %v", ok, err)
	}
	client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{snapshotGVR: "VolumeSnapshotList"})
	client.PrependReactor("list", "volumesnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(snapshotGVR.GroupResource(), "")
	})
	if ok, err := NewStatusReader("fjord-vms", "kvirt", client).SnapshotsSupported(context.Background()); err != nil || ok {
		t.Fatalf("not installed: %v %v", ok, err)
	}
}
