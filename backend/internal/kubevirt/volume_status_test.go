package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func dvObject(volumeID, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": VolumeDataVolumeName(volumeID), "namespace": "fjord-vms",
			"labels": map[string]any{"fjord-cloud.io/volume": volumeHash(volumeID)}},
		"status": map[string]any{"phase": phase},
	}}
}

// vmiObject is a VMI whose volumeStatus lists the given volumes with their hotplug phases.
func vmiObject(vmID string, phases map[string]string) *unstructured.Unstructured {
	var statuses []any
	for volumeID, phase := range phases {
		statuses = append(statuses, map[string]any{"name": volumeDiskName(volumeID), "phase": phase, "message": "msg-" + phase})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": vmID, "namespace": "fjord-vms"},
		"status":   map[string]any{"phase": "Running", "volumeStatus": statuses},
	}}
}

func TestVolumeStateTable(t *testing.T) {
	attached := domain.Volume{ID: "v1", VMID: "vm-a"}
	free := domain.Volume{ID: "v1"}
	cases := []struct {
		name string
		v    domain.Volume
		dv   *unstructured.Unstructured
		vmis []*unstructured.Unstructured
		want string
	}{
		{"no DataVolume", free, nil, nil, "Missing"},
		{"importing", free, dvObject("v1", "ImportInProgress"), nil, "Creating"},
		{"pending blank", free, dvObject("v1", ""), nil, "Creating"},
		{"failed", free, dvObject("v1", "Failed"), nil, "Failed"},
		{"ready and free", free, dvObject("v1", "Succeeded"), nil, "Available"},
		{"free but still in a VMI", free, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "Ready"})}, "Detaching"},
		{"detached before it was made", free, dvObject("v1", "ImportInProgress"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "Pending"})}, "Detaching"},
		{"attached to a stopped VM", attached, dvObject("v1", "Succeeded"), nil, "InUse"},
		{"attached and ready", attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "Ready"})}, "InUse"},
		{"attached, hotplug in progress", attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "AttachedToNode"})}, "Attaching"},
		{"attached, not yet seen", attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", nil)}, "Attaching"},
		{"attached, hotplug failed", attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "Failed"})}, "Failed"},
		{"attached, other VMI irrelevant", attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-b", map[string]string{"v1": "Ready"})}, "InUse"},
	}
	for _, tc := range cases {
		got := volumeState(tc.v, tc.dv, tc.vmis, nil)
		if got.Status != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got.Status, tc.want)
		}
	}
	if got := volumeState(attached, dvObject("v1", "Succeeded"), []*unstructured.Unstructured{vmiObject("vm-a", map[string]string{"v1": "Failed"})}, nil); got.Message != "msg-Failed" {
		t.Errorf("hotplug failure message %q", got.Message)
	}
}

func TestVolumeStatesDetachingWhileOldVMIHoldsIt(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, dvObject("v1", "Succeeded"), dvObject("v2", "Succeeded"), vmiObject("vm-gone", map[string]string{"v1": "Ready"}))
	r := NewStatusReader("fjord-vms", "kvirt", client)
	states, err := r.VolumeStates(context.Background(), []domain.Volume{{ID: "v1"}, {ID: "v2"}, {ID: "v3"}})
	if err != nil {
		t.Fatal(err)
	}
	if states["v1"].Status != "Detaching" || states["v2"].Status != "Available" || states["v3"].Status != "Missing" {
		t.Fatalf("states %#v", states)
	}
}

// A restored database can be older than a volume's disks. A disk numbered past what the database knows is newer than
// it, and when the volume's current disk is not there, which disk is in use cannot be told: neither is taken for stale.
func TestStaleDisksLeaveWhatTheDatabaseDoesNotKnow(t *testing.T) {
	v := domain.Volume{ID: "p-v", DiskGeneration: 1, RevertDisk: 1}
	names := func(generations ...int) []string {
		var n []string
		for _, g := range generations {
			n = append(n, VolumeClaimName(v.ID, g))
		}
		return n
	}
	for _, c := range []struct {
		on    []int
		stale []int
	}{
		{[]int{0, 1}, []int{0}},
		{[]int{0, 1, 2, 3}, []int{0}}, // 2 and 3 came after the backup
		{[]int{0, 2}, nil},            // the current disk, 1, is not there
	} {
		if got := staleDisks(v, names(c.on...)); !reflect.DeepEqual(got, c.stale) {
			t.Errorf("disks %v: stale %v, want %v", c.on, got, c.stale)
		}
	}
}

// volumeLists are the kinds VolumeStates lists.
var volumeLists = map[schema.GroupVersionResource]string{
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}:         "VirtualMachineList",
	{Version: "v1", Resource: "persistentvolumeclaims"}:                        "PersistentVolumeClaimList",
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "cdiconfigs"}:     "CDIConfigList",
}

// A database restored from a backup older than a revert has a volume on disk 0, which the revert deleted, and
// detached, while a VM uses the disk the revert made. Its disk is not there, but a VM using it comes first: the
// volume is not missing, and so cannot be deleted. The same goes for a VM that is stopped and has it in its spec.
func TestAVolumeAVMUsesIsNotMissing(t *testing.T) {
	newer := func(volumeID string) *unstructured.Unstructured {
		dv := dvObject(volumeID, "Succeeded")
		dv.SetName(VolumeClaimName(volumeID, 1))
		return dv
	}
	stopped := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": "platform-db", "namespace": "fjord-vms"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": []any{
			map[string]any{"name": volumeDiskName("platform-v2"), "persistentVolumeClaim": map[string]any{"claimName": VolumeClaimName("platform-v2", 1)}},
		}}}},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists,
		newer("platform-v1"), newer("platform-v2"), vmiObject("platform-web", map[string]string{"platform-v1": "Ready"}), stopped)
	r := NewStatusReader("fjord-vms", "kvirt", client)
	states, err := r.VolumeStates(context.Background(), []domain.Volume{{ID: "platform-v1"}, {ID: "platform-v2"}, {ID: "platform-v3"}})
	if err != nil {
		t.Fatal(err)
	}
	if st := states["platform-v1"]; st.Status != VolumeDetaching || !strings.Contains(st.Message, "platform-web") {
		t.Errorf("running vm: %+v", st)
	}
	if st := states["platform-v2"]; st.Status != VolumeDetaching || !strings.Contains(st.Message, "platform-db") {
		t.Errorf("stopped vm: %+v", st)
	}
	if st := states["platform-v3"]; st.Status != VolumeMissing {
		t.Errorf("nobody's: %+v", st)
	}
}

// The disks of a VM made from a backup are told in the backup's order: made, being made, failed, or not there.
func TestVMDiskStates(t *testing.T) {
	root := dvObject("x", "Succeeded")
	root.SetName(RootDiskName("platform-web2", 0))
	failed := dvObject("platform-b", "Failed")
	failed.Object["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False", "message": "no space"}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, root,
		dvObject("platform-a", "ImportInProgress"), failed)
	r := NewStatusReader("fjord-vms", "kvirt", client)
	states, err := r.VMDiskStates(context.Background(), domain.VirtualMachine{ID: "platform-web2"},
		[]domain.Volume{{ID: "platform-a"}, {ID: "platform-b"}, {ID: "platform-c"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{VolumeAvailable, VolumeCreating, VolumeFailed, VolumeMissing}
	if len(states) != len(want) {
		t.Fatalf("states %+v", states)
	}
	for i, w := range want {
		if states[i].Status != w {
			t.Errorf("disk %d: %+v, want %s", i, states[i], w)
		}
	}
}

// A volume whose disk asks for less than its size, or has been given less than it asks for, is growing; what the
// cluster says against it is passed on. Growing does not change what the volume is otherwise.
func TestVolumeStatesSayWhenADiskIsGrowing(t *testing.T) {
	want := claimBytes(40<<30, 0.06)
	pvc := func(volumeID string, request, capacity int64, condition map[string]any) *unstructured.Unstructured {
		status := map[string]any{"capacity": map[string]any{"storage": strconv.FormatInt(capacity, 10)}}
		if condition != nil {
			status["conditions"] = []any{condition}
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": VolumeDataVolumeName(volumeID), "namespace": "fjord-vms"},
			"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": strconv.FormatInt(request, 10)}}},
			"status":   status}}
	}
	config := &unstructured.Unstructured{Object: cdiConfig(map[string]any{"global": "0.06"})}
	growable := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
		"metadata": map[string]any{"name": "kvirt"}, "allowVolumeExpansion": true}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, config, growable,
		dvObject("asked", "Succeeded"), pvc("asked", claimBytes(20<<30, 0.06), claimBytes(20<<30, 0.06), nil),
		dvObject("given", "Succeeded"), pvc("given", want, claimBytes(20<<30, 0.06), nil),
		dvObject("grown", "Succeeded"), pvc("grown", want, want, nil),
		dvObject("refused", "Succeeded"), pvc("refused", want, claimBytes(20<<30, 0.06),
			map[string]any{"type": "ControllerResizeError", "status": "True", "message": "no room on the server"}))
	r := NewStatusReader("fjord-vms", "kvirt", client)
	var volumes []domain.Volume
	for _, id := range []string{"asked", "given", "grown", "refused"} {
		volumes = append(volumes, domain.Volume{ID: id, SizeBytes: 40 << 30})
	}
	states, err := r.VolumeStates(context.Background(), volumes)
	if err != nil {
		t.Fatal(err)
	}
	for id, growing := range map[string]bool{"asked": true, "given": true, "grown": false, "refused": true} {
		if st := states[id]; st.Growing != growing || st.Status != VolumeAvailable {
			t.Errorf("%s: %+v, want growing %v", id, st, growing)
		}
	}
	if states["refused"].GrowMessage != "no room on the server" || states["given"].GrowMessage != "" {
		t.Errorf("messages %q %q", states["refused"].GrowMessage, states["given"].GrowMessage)
	}
	// Where disks cannot grow, a volume the database grew still shows as growing and says why; a claim that only asks
	// for less than CDI would now, as after its room for the file system changed, is as it is.
	if err := client.Resource(schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}).
		Delete(context.Background(), "kvirt", v1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}).Namespace("fjord-vms").
		Create(context.Background(), pvc("older", claimBytes(40<<30, 0.03), claimBytes(40<<30, 0.03), nil), v1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	volumes = append(volumes, domain.Volume{ID: "older", SizeBytes: 40 << 30})
	r = NewStatusReader("fjord-vms", "kvirt", client) // what the class said is kept a while
	if states, err = r.VolumeStates(context.Background(), volumes); err != nil {
		t.Fatal(err)
	}
	for id, growing := range map[string]bool{"asked": true, "given": true, "refused": true, "grown": false, "older": false} {
		st := states[id]
		message := map[bool]string{true: notGrownMessage}[growing]
		if id == "refused" {
			message = "no room on the server" // what the cluster says comes first
		}
		if st.Growing != growing || st.GrowMessage != message {
			t.Errorf("where disks cannot grow, %s: %+v, want growing %v", id, st, growing)
		}
	}
}

// A storage class that cannot be read says nothing of whether disks grow: a volume whose claim asks for less than its
// size is not said to be on storage that does not let disks grow.
func TestAnUnreadStorageClassSaysNothingOfGrowth(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists,
		&unstructured.Unstructured{Object: growClaim(VolumeClaimName("asked", 0), strconv.FormatInt(claimBytes(20<<30, 0.06), 10),
			strconv.FormatInt(claimBytes(20<<30, 0.06), 10))})
	client.PrependReactor("get", "storageclasses", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the cluster did not answer")
	})
	states, err := NewStatusReader("fjord-vms", "kvirt", client).VolumeStates(context.Background(), []domain.Volume{{ID: "asked", SizeBytes: 40 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	if st := states["asked"]; st.GrowMessage == notGrownMessage {
		t.Errorf("an unread class is said not to let disks grow: %+v", st)
	}
}

// Disks can grow only where the storage class lets them.
func TestVolumeGrowthOnlyWhereTheStorageClassAllowsIt(t *testing.T) {
	class := func(name string, allow any) *unstructured.Unstructured {
		sc := map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": map[string]any{"name": name}, "provisioner": "x"}
		if allow != nil {
			sc["allowVolumeExpansion"] = allow
		}
		return &unstructured.Unstructured{Object: sc}
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, class("grows", true), class("fixed", false), class("unsaid", nil))
	for name, want := range map[string]bool{"grows": true, "fixed": false, "unsaid": false, "gone": false, "": false} {
		got, _ := NewStatusReader("fjord-vms", name, client).VolumeGrowthSupported(context.Background())
		if got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}
