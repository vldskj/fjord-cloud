package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func diskNamed(t *testing.T, vm map[string]any, name string) map[string]any {
	t.Helper()
	for _, d := range at(t, vm, "spec", "template", "spec", "domain", "devices", "disks").([]any) {
		if m := d.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

func volumeNamed(t *testing.T, vm map[string]any, name string) map[string]any {
	t.Helper()
	for _, v := range at(t, vm, "spec", "template", "spec", "volumes").([]any) {
		if m := v.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

func plainPlan() domain.VirtualMachineProvisioningPlan {
	return domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", Name: "web", ImageID: "platform-cirros",
			CPU: 1, MemoryBytes: 1 << 30, RootDiskBytes: 10 << 30},
		Image: domain.Image{SourceURL: "https://example.invalid/cirros.img"},
	}
}

// Every new VM has an empty CD-ROM drive an ISO can be put in while it runs. It boots from its root disk, never from
// the drive, and an ISO install keeps its own CD-ROMs.
func TestNewVMHasAnEmptyMediaDrive(t *testing.T) {
	for _, plan := range []domain.VirtualMachineProvisioningPlan{plainPlan(), isoPlan("windows", domain.FirmwareEFI, true)} {
		applier := &recordingApplier{}
		if err := NewProvisioner("fjord-vms", "kvirt", applier).CreateVirtualMachine(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
		var vm map[string]any
		for _, r := range applier.resources {
			if r["kind"] == "VirtualMachine" {
				vm = decoded(t, r)
			}
		}
		drive := diskNamed(t, vm, "cdrom-media")
		if !reflect.DeepEqual(drive, map[string]any{"name": "cdrom-media", "cdrom": map[string]any{"bus": "sata"}}) {
			t.Fatalf("%s: drive %v", plan.VirtualMachine.ID, drive)
		}
		if volumeNamed(t, vm, "cdrom-media") != nil {
			t.Fatalf("%s: the drive is not empty", plan.VirtualMachine.ID)
		}
		if order := diskNamed(t, vm, "rootdisk")["bootOrder"]; order != float64(1) {
			t.Fatalf("%s: root boot order %v", plan.VirtualMachine.ID, order)
		}
		if plan.InstallISO != nil && diskNamed(t, vm, "cdrom-0")["bootOrder"] != float64(2) {
			t.Fatalf("the install CD-ROM lost its boot order")
		}
	}
}

// Kubernetes workers are made without the drive.
func TestKubernetesWorkersHaveNoMediaDrive(t *testing.T) {
	vm := decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)
	if diskNamed(t, vm, "cdrom-media") != nil {
		t.Fatal("BuildResources added the drive")
	}
}

func readyISO() domain.Image {
	size := int64(700 << 20)
	min := domain.MinRootDiskBytes(size)
	return domain.Image{ID: "platform-tools", Format: domain.ImageFormatISO, Status: "Ready", CacheStatus: domain.ImageCacheReady,
		CacheVolume: domain.ImageCacheVolumeName("platform-tools"), VirtualSizeBytes: &size, MinRootDiskBytes: &min}
}

// An ISO goes in as a new copy of its cache, made as the root disk is, that the drive then holds and can give up
// while the VM runs.
func TestInsertMediaCopiesTheISOIntoTheDrive(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)}
	addMediaDrive(applier.vm)
	p := NewProvisioner("fjord-vms", "kvirt", applier)
	p.SetDiskAccessMode("ReadWriteMany")
	vm := plainPlan().VirtualMachine
	if err := p.InsertMedia(context.Background(), vm, readyISO(), 2); err != nil {
		t.Fatal(err)
	}
	if len(applier.resources) != 1 || applier.calls[0] != "create DataVolume/platform-web-cdrom-media-2" {
		t.Fatalf("made %v", applier.calls)
	}
	dv := decoded(t, applier.resources[0])
	if got := at(t, dv, "spec", "pvc", "accessModes"); !reflect.DeepEqual(got, []any{"ReadWriteMany"}) {
		t.Fatalf("access modes %v", got)
	}
	if got := at(t, dv, "spec", "source", "pvc", "name"); got != readyISO().CacheVolume {
		t.Fatalf("source %v", got)
	}
	if got := at(t, dv, "spec", "pvc", "resources", "requests", "storage"); got != "1Gi" {
		t.Fatalf("size %v", got)
	}
	want := map[string]any{"name": "cdrom-media", "dataVolume": map[string]any{"name": "platform-web-cdrom-media-2", "hotpluggable": true}}
	if got := volumeNamed(t, applier.vm, "cdrom-media"); !reflect.DeepEqual(got, want) {
		t.Fatalf("drive volume %v", got)
	}
}

// A copy of that name already in the cluster was not made for this insert: it is left as it is, and the drive keeps
// what it had.
func TestInsertMediaLeavesACopyInTheWay(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)}
	addMediaDrive(applier.vm)
	applier.existing = []map[string]any{{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": "platform-web-cdrom-media-1"}}}
	err := NewProvisioner("fjord-vms", "kvirt", applier).InsertMedia(context.Background(), plainPlan().VirtualMachine, readyISO(), 1)
	if !errors.Is(err, ErrMadeElsewhere) {
		t.Fatalf("expected the copy in the way refused, got %v", err)
	}
	if volumeNamed(t, applier.vm, "cdrom-media") != nil || len(applier.deletedResources) != 0 {
		t.Fatalf("the drive changed or something was deleted: %v", applier.deletedResources)
	}
}

// A VM made before the drive gets it with its first ISO, which is put in only while it is stopped.
func TestInsertMediaAddsTheDriveToAnOldVM(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)}
	p := NewProvisioner("fjord-vms", "kvirt", applier)
	if drive, holds, err := p.MediaDrive(context.Background(), plainPlan().VirtualMachine); err != nil || drive || holds != 0 {
		t.Fatalf("old VM drive %v %d %v", drive, holds, err)
	}
	if err := p.InsertMedia(context.Background(), plainPlan().VirtualMachine, readyISO(), 1); err != nil {
		t.Fatal(err)
	}
	if diskNamed(t, applier.vm, "cdrom-media") == nil || diskNamed(t, applier.vm, "rootdisk")["bootOrder"] != int64(1) {
		t.Fatalf("drive %v root %v", diskNamed(t, applier.vm, "cdrom-media"), diskNamed(t, applier.vm, "rootdisk"))
	}
	if drive, holds, err := p.MediaDrive(context.Background(), plainPlan().VirtualMachine); err != nil || !drive || holds != 1 {
		t.Fatalf("drive after insert %v %d %v", drive, holds, err)
	}
}

// Taking the ISO out empties the drive and keeps it; the copy goes later, once the VM has let it go.
func TestEjectMediaEmptiesTheDrive(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)}
	p := NewProvisioner("fjord-vms", "kvirt", applier)
	if err := p.InsertMedia(context.Background(), plainPlan().VirtualMachine, readyISO(), 1); err != nil {
		t.Fatal(err)
	}
	if err := p.EjectMedia(context.Background(), plainPlan().VirtualMachine); err != nil {
		t.Fatal(err)
	}
	if drive, holds, err := p.MediaDrive(context.Background(), plainPlan().VirtualMachine); err != nil || !drive || holds != 0 {
		t.Fatalf("drive after eject %v %d %v", drive, holds, err)
	}
	if volumeNamed(t, applier.vm, "cdrom-media") != nil || diskNamed(t, applier.vm, "cdrom-media") == nil || len(applier.deletedResources) != 0 {
		t.Fatalf("drive %v volume %v deleted %v", diskNamed(t, applier.vm, "cdrom-media"), volumeNamed(t, applier.vm, "cdrom-media"), applier.deletedResources)
	}
	applier.vm = nil
	if err := p.EjectMedia(context.Background(), plainPlan().VirtualMachine); err != nil {
		t.Fatalf("eject from a VM gone: %v", err)
	}
}

// Every copy a VM's drive has had goes with the VM, and the cluster has let the VM go only when they are gone.
// A VM's copies are every one its drive has had, but disks that were in the way of a copy; they are not among the disks
// deleted by name.
func TestVMMediaGenerationsHoldEveryCopy(t *testing.T) {
	vm := domain.VirtualMachine{ID: "p-x", MediaImageID: "p-iso", MediaGeneration: 2, MediaNewest: 3}
	if got := vmMediaGenerations(vm); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("copies %v", got)
	}
	vm.MediaImageID = ""
	if got := vmMediaGenerations(vm); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("an ejected copy is left out: %v", got)
	}
	vm.MediaLeft = []int{2}
	if got := vmMediaGenerations(vm); !slices.Equal(got, []int{1, 3}) {
		t.Fatalf("a disk that was in the way goes with the VM: %v", got)
	}
	for _, name := range vmDiskNames(vm) {
		if strings.Contains(name, "cdrom-media") {
			t.Fatalf("%s is deleted by name", name)
		}
	}
}

// Deleting a VM deletes the copies marked as its own and leaves any other disk of their names, which does not hold
// the delete up; nor is the VM waited for until such a disk goes.
func TestDeleteVirtualMachineDeletesOnlyItsMarkedCopies(t *testing.T) {
	vm := plainPlan().VirtualMachine
	vm.CreatedAt = time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)
	vm.MediaNewest = 2
	marked := func(apiVersion, kind string, generation int, ours bool) map[string]any {
		meta := map[string]any{"name": MediaName(vm.ID, generation), "namespace": "fjord-vms"}
		if ours {
			annotations := map[string]any{}
			for k, v := range mediaMarks(vm, generation) {
				annotations[k] = v
			}
			meta["annotations"] = annotations
		}
		return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	}
	existing := []map[string]any{
		marked("cdi.kubevirt.io/v1beta1", "DataVolume", 1, true), marked("v1", "PersistentVolumeClaim", 1, true),
		marked("cdi.kubevirt.io/v1beta1", "DataVolume", 2, false),
	}
	applier := &recordingApplier{existing: existing}
	if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteVirtualMachine(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	var copies []string
	for _, r := range applier.deletedResources {
		if name := nameOf(r); strings.Contains(name, "cdrom-media") {
			copies = append(copies, r["kind"].(string)+" "+name)
		}
	}
	want := []string{"DataVolume " + MediaName(vm.ID, 1), "PersistentVolumeClaim " + MediaName(vm.ID, 1)}
	if !slices.Equal(copies, want) {
		t.Fatalf("deleted %v, want %v", copies, want)
	}

	var objects []runtime.Object
	for _, obj := range existing {
		objects = append(objects, &unstructured.Unstructured{Object: obj})
	}
	left, err := mediaReader(objects...).VirtualMachineLeft(context.Background(), vm)
	if err != nil || !slices.Equal(left, []string{"DataVolume " + MediaName(vm.ID, 1), "PersistentVolumeClaim " + MediaName(vm.ID, 1)}) {
		t.Fatalf("left %v %v", left, err)
	}
}

// A copy whose DataVolume is the VM's and claim another's, or the other way round, is left whole by the delete, and so
// is not waited for: the VM does not stay deleting for it.
func TestHalfMarkedCopyIsNeitherDeletedNorWaitedFor(t *testing.T) {
	vm := plainPlan().VirtualMachine
	vm.CreatedAt = time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)
	vm.MediaNewest = 1
	copyPart := func(apiVersion, kind string, ours bool) map[string]any {
		meta := map[string]any{"name": MediaName(vm.ID, 1), "namespace": "fjord-vms"}
		if ours {
			annotations := map[string]any{}
			for k, v := range mediaMarks(vm, 1) {
				annotations[k] = v
			}
			meta["annotations"] = annotations
		}
		return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	}
	for _, c := range []struct {
		name              string
		dvOurs, claimOurs bool
	}{{"the DataVolume ours, the claim another's", true, false}, {"the DataVolume another's, the claim ours", false, true}} {
		existing := []map[string]any{copyPart("cdi.kubevirt.io/v1beta1", "DataVolume", c.dvOurs), copyPart("v1", "PersistentVolumeClaim", c.claimOurs)}
		applier := &recordingApplier{existing: existing}
		if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteVirtualMachine(context.Background(), vm); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for _, r := range applier.deletedResources {
			if strings.Contains(nameOf(r), "cdrom-media") {
				t.Errorf("%s: deleted %s", c.name, r["kind"])
			}
		}
		var objects []runtime.Object
		for _, obj := range existing {
			objects = append(objects, &unstructured.Unstructured{Object: obj})
		}
		left, err := mediaReader(objects...).VirtualMachineLeft(context.Background(), vm)
		if err != nil || len(left) != 0 {
			t.Errorf("%s: waits for %v %v", c.name, left, err)
		}
	}
}

func mediaVM(name, drive string) *unstructured.Unstructured {
	disks := []any{map[string]any{"name": "rootdisk"}, map[string]any{"name": "cdrom-media", "cdrom": map[string]any{"bus": "sata"}}}
	volumes := []any{map[string]any{"name": "rootdisk", "dataVolume": map[string]any{"name": name + "-rootdisk"}}}
	if drive != "" {
		volumes = append(volumes, map[string]any{"name": "cdrom-media", "dataVolume": map[string]any{"name": drive, "hotpluggable": true}})
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{"disks": disks}}, "volumes": volumes}}}}}
}

// mediaVMI is a running instance whose spec has the drive holding spec and whose status has status, in phase.
func mediaVMI(name, spec, status, phase string) *unstructured.Unstructured {
	volumes := []any{}
	if spec != "" {
		volumes = append(volumes, map[string]any{"name": "cdrom-media", "dataVolume": map[string]any{"name": spec, "hotpluggable": true}})
	}
	statuses := []any{}
	if status != "" {
		statuses = append(statuses, map[string]any{"name": "cdrom-media", "phase": phase, "persistentVolumeClaimInfo": map[string]any{"claimName": status}})
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		"spec":     map[string]any{"volumes": volumes},
		"status":   map[string]any{"volumeStatus": statuses}}}
}

func mediaReader(objs ...runtime.Object) *StatusReader {
	lists := map[schema.GroupVersionResource]string{
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
		{Version: "v1", Resource: "persistentvolumeclaims"}:                        "PersistentVolumeClaimList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}:         "VirtualMachineList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
	}
	return &StatusReader{client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, objs...), namespace: "fjord-vms"}
}

// What the drive shows: the copy being made, then going in, then in; and an old copy goes only once neither the VM
// nor its instance has it.
func TestMediaStates(t *testing.T) {
	r := mediaReader(
		// a: stopped, copy 1 made and in the drive.
		mediaVM("p-a", "p-a-cdrom-media-1"), copyDV("p-a", 1, "Succeeded"),
		// b: running, swapped from 1 to 2; the instance still has 1, so 1 stays.
		mediaVM("p-b", "p-b-cdrom-media-2"), mediaVMI("p-b", "p-b-cdrom-media-1", "p-b-cdrom-media-1", "Ready"),
		copyDV("p-b", 1, "Succeeded"), copyDV("p-b", 2, "Succeeded"),
		// c: running, swapped and in: 1 is free to go.
		mediaVM("p-c", "p-c-cdrom-media-2"), mediaVMI("p-c", "p-c-cdrom-media-2", "p-c-cdrom-media-2", "Ready"),
		copyDV("p-c", 1, "Succeeded"), copyDV("p-c", 2, "Succeeded"),
		// d: running, ejected, the instance still lists it in its status: ejecting, and it stays.
		mediaVM("p-d", ""), mediaVMI("p-d", "", "p-d-cdrom-media-1", "Detaching"), copyDV("p-d", 1, "Succeeded"),
		// e: the copy is still being made.
		mediaVM("p-e", "p-e-cdrom-media-1"), copyDV("p-e", 1, "CloneInProgress"),
		// f: a copy numbered past what the database knows is left.
		mediaVM("p-f", ""), copyDV("p-f", 4, "Succeeded"),
		// g: made before the drive.
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
			"metadata": map[string]any{"name": "p-g", "namespace": "fjord-vms"},
			"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{"disks": []any{}}}}}}}},
		// h: the copy failed.
		mediaVM("p-h", "p-h-cdrom-media-1"), copyDV("p-h", 1, "Failed"),
		// i: copy 1 was a disk in the way, not ours.
		mediaVM("p-i", ""), rootDV("p-i-cdrom-media-1", "Succeeded"),
		// j: copy 1's DataVolume is ours but its claim another's; k: a disk of copy 1's name not marked at all. A delete
		// leaves both, so neither keeps the drive from being cleared.
		mediaVM("p-j", ""), copyDV("p-j", 1, "Succeeded"), copyClaim("p-j-cdrom-media-1", nil),
		mediaVM("p-k", ""), rootDV("p-k-cdrom-media-1", "Succeeded"),
		// l: an insert of copy 2 recorded as failed and put back reached the VM later; m: the same with the drive put
		// back empty. The copy the VM holds is held, not stale.
		mediaVM("p-l", "p-l-cdrom-media-2"), copyDV("p-l", 1, "Succeeded"), copyDV("p-l", 2, "Succeeded"),
		mediaVM("p-m", "p-m-cdrom-media-1"), copyDV("p-m", 1, "Succeeded"),
	)
	vms := []domain.VirtualMachine{
		{ID: "p-a", MediaImageID: "iso", MediaGeneration: 1, MediaNewest: 1},
		{ID: "p-b", MediaImageID: "iso", MediaGeneration: 2, MediaNewest: 2},
		{ID: "p-c", MediaImageID: "iso", MediaGeneration: 2, MediaNewest: 2},
		{ID: "p-d", MediaNewest: 1},
		{ID: "p-e", MediaImageID: "iso", MediaGeneration: 1, MediaNewest: 1},
		{ID: "p-f", MediaNewest: 3},
		{ID: "p-g"},
		{ID: "p-h", MediaImageID: "iso", MediaGeneration: 1, MediaNewest: 1},
		{ID: "p-i", MediaNewest: 2, MediaLeft: []int{1}},
		{ID: "p-j", MediaNewest: 1},
		{ID: "p-k", MediaNewest: 1},
		{ID: "p-l", MediaImageID: "iso", MediaGeneration: 1, MediaNewest: 2},
		{ID: "p-m", MediaNewest: 1},
	}
	states, err := r.MediaStates(context.Background(), vms)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]MediaState{
		"p-a": {Drive: true, Status: MediaInserted, Cleared: true},
		"p-b": {Drive: true, Status: MediaInserting, Held: []int{1}},
		"p-c": {Drive: true, Status: MediaInserted, Stale: []int{1}},
		"p-d": {Drive: true, Status: MediaEjecting, Held: []int{1}},
		"p-e": {Drive: true, Status: MediaInserting, Message: "waiting for snapshot", Cleared: true},
		"p-f": {Drive: true, Status: MediaEmpty, Cleared: true},
		"p-g": {Status: MediaEmpty, Cleared: true},
		"p-h": {Drive: true, Status: MediaFailed, Message: "waiting for snapshot", Cleared: true},
		"p-i": {Drive: true, Status: MediaEmpty, Cleared: true},
		"p-j": {Drive: true, Status: MediaEmpty, Cleared: true},
		"p-k": {Drive: true, Status: MediaEmpty, Cleared: true},
		"p-l": {Drive: true, Status: MediaFailed, Message: "the drive does not hold the copy; put the ISO in again", Held: []int{2}},
		"p-m": {Drive: true, Status: MediaEmpty, Held: []int{1}},
	}
	for id, w := range want {
		if got := states[id]; !reflect.DeepEqual(got, w) {
			t.Errorf("%s: got %+v, want %+v", id, got, w)
		}
	}
}

// The state of a drive cannot be told while the cluster cannot be read.
func TestMediaStatesUnread(t *testing.T) {
	r := mediaReader()
	r.client.(*dynamicfake.FakeDynamicClient).PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("cluster down")
	})
	for _, vms := range [][]domain.VirtualMachine{{{ID: "p-a"}}, {{ID: "p-a"}, {ID: "p-b"}}} {
		if _, err := r.MediaStates(context.Background(), vms); err == nil {
			t.Fatalf("%d VMs: expected an error", len(vms))
		}
	}
}

// The drive of one VM, as its detail reads it, is read by name: nothing in the namespace is listed.
func TestOneDriveIsReadByName(t *testing.T) {
	r := mediaReader(
		mediaVM("p-c", "p-c-cdrom-media-2"), mediaVMI("p-c", "p-c-cdrom-media-2", "p-c-cdrom-media-2", "Ready"),
		copyDV("p-c", 1, "Succeeded"), copyDV("p-c", 2, "Succeeded"),
	)
	r.client.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("listed")
	})
	states, err := r.MediaStates(context.Background(), []domain.VirtualMachine{{ID: "p-c", MediaImageID: "iso", MediaGeneration: 2, MediaNewest: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if want := (MediaState{Drive: true, Status: MediaInserted, Stale: []int{1}}); !reflect.DeepEqual(states["p-c"], want) {
		t.Fatalf("got %+v, want %+v", states["p-c"], want)
	}
	// Copies up to the one known cleared are not looked for.
	r = mediaReader(mediaVM("p-a", ""), copyDV("p-a", 1, "Succeeded"))
	r.client.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("listed")
	})
	states, err = r.MediaStates(context.Background(), []domain.VirtualMachine{{ID: "p-a", MediaNewest: 1, MediaCleared: 1}})
	if err != nil || !reflect.DeepEqual(states["p-a"], MediaState{Drive: true, Status: MediaEmpty, Cleared: true}) {
		t.Fatalf("cleared: %+v %v", states["p-a"], err)
	}
}

// A copy carries whose it is, so that only a copy made for this VM, of this number, is ever deleted as one.
func TestInsertMediaMarksTheCopyAsTheVMs(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", plainPlan()).VirtualMachine)}
	addMediaDrive(applier.vm)
	vm := plainPlan().VirtualMachine
	vm.CreatedAt = time.Date(2026, 12, 28, 9, 30, 0, 123456000, time.UTC)
	if err := NewProvisioner("fjord-vms", "kvirt", applier).InsertMedia(context.Background(), vm, readyISO(), 2); err != nil {
		t.Fatal(err)
	}
	dv := decoded(t, applier.resources[0])
	want := map[string]any{mediaOfAnnotation: vm.ID, mediaGenerationAnnotation: "2", mediaVMCreatedAnnotation: "2026-12-28T09:30:00.123456Z"}
	got, _ := at(t, dv, "metadata", "annotations").(map[string]any)
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("annotations %v, want %v", got, want)
		}
	}
	if labels, _ := at(t, dv, "metadata", "labels").(map[string]any); labels[mediaCopyLabel] != "true" {
		t.Fatalf("labels %v", labels)
	}
}

// A copy is deleted only when it says it is this VM's, of this number; its claim goes with it. Anything else of that
// name is left as it is.
func TestDeleteMediaDeletesOnlyTheVMsOwnCopy(t *testing.T) {
	vm := plainPlan().VirtualMachine
	vm.CreatedAt = time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)
	name := MediaName(vm.ID, 3)
	marks := func(id, gen, created string) map[string]any {
		return map[string]any{mediaOfAnnotation: id, mediaGenerationAnnotation: gen, mediaVMCreatedAnnotation: created}
	}
	dv := func(annotations map[string]any) map[string]any {
		return map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
			"metadata": map[string]any{"name": name, "labels": map[string]any{mediaCopyLabel: "true"}, "annotations": annotations}}
	}
	claim := func(meta map[string]any) map[string]any {
		meta["name"] = name
		return map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta}
	}
	owned := map[string]any{"ownerReferences": []any{map[string]any{"kind": "DataVolume", "name": name}}}
	ours := marks(vm.ID, "3", "2026-12-28T09:30:00Z")
	for _, c := range []struct {
		name     string
		existing []map[string]any
		deleted  []string
	}{
		{"ours, with its claim", []map[string]any{dv(ours), claim(owned)}, []string{"DataVolume", "PersistentVolumeClaim"}},
		{"ours, its claim marked", []map[string]any{dv(ours), claim(map[string]any{"annotations": ours})}, []string{"DataVolume", "PersistentVolumeClaim"}},
		{"a claim left marked as ours", []map[string]any{claim(map[string]any{"annotations": ours})}, []string{"PersistentVolumeClaim"}},
		{"another VM of the name, made before", []map[string]any{dv(marks(vm.ID, "3", "2026-12-27T09:30:00Z")), claim(owned)}, nil},
		{"another number", []map[string]any{dv(marks(vm.ID, "2", "2026-12-28T09:30:00Z"))}, nil},
		{"unmarked", []map[string]any{dv(nil), claim(owned)}, nil},
		{"a claim alone, unmarked", []map[string]any{claim(owned)}, nil},
		{"nothing", nil, nil},
	} {
		applier := &recordingApplier{existing: c.existing}
		if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteMedia(context.Background(), vm, []int{3}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var deleted []string
		for _, r := range applier.deletedResources {
			deleted = append(deleted, r["kind"].(string))
		}
		if !reflect.DeepEqual(deleted, c.deleted) {
			t.Errorf("%s: deleted %v, want %v", c.name, deleted, c.deleted)
		}
	}
	// What is deleted is what was read: the UID it had, and none was read for an object that has none.
	read := dv(ours)
	read["metadata"].(map[string]any)["uid"] = "dv-uid"
	readClaim := claim(map[string]any{"uid": "claim-uid", "ownerReferences": owned["ownerReferences"]})
	applier := &recordingApplier{existing: []map[string]any{read, readClaim}}
	if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteMedia(context.Background(), vm, []int{3}); err != nil {
		t.Fatal(err)
	}
	var uids []any
	for _, r := range applier.deletedResources {
		uids = append(uids, r["metadata"].(map[string]any)["uid"])
	}
	if !reflect.DeepEqual(uids, []any{"dv-uid", "claim-uid"}) {
		t.Fatalf("deleted with %v", uids)
	}
	// Put in its place meanwhile: the API server refuses, and the copy is kept, not an error.
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, name, errors.New("uid differs"))
	applier = &recordingApplier{existing: []map[string]any{read, readClaim},
		deleteErrs: map[string]error{"DataVolume": conflict, "PersistentVolumeClaim": conflict}}
	if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteMedia(context.Background(), vm, []int{3}); err != nil {
		t.Fatalf("replaced meanwhile: %v", err)
	}
	applier = &recordingApplier{existing: []map[string]any{dv(ours)}, listErr: errors.New("cluster down")}
	if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteMedia(context.Background(), vm, []int{3}); err == nil || len(applier.deletedResources) != 0 {
		t.Fatalf("unread: %v, deleted %v", err, applier.deletedResources)
	}
}

// copyDV is copy generation of the drive of a VM made at the zero time, as the tests' VMs are, marked as that VM's.
func copyDV(vmID string, generation int, phase string) *unstructured.Unstructured {
	dv := rootDV(MediaName(vmID, generation), phase)
	annotations := map[string]any{}
	for k, v := range mediaMarks(domain.VirtualMachine{ID: vmID}, generation) {
		annotations[k] = v
	}
	dv.Object["metadata"].(map[string]any)["annotations"] = annotations
	return dv
}

// copyClaim is a claim of a copy's name with these annotations, owned by nothing.
func copyClaim(name string, annotations map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name, "namespace": "fjord-vms"}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta}}
}
