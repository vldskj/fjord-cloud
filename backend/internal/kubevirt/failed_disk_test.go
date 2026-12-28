package kubevirt

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestFailedDiskKeepsAVMOff(t *testing.T) {
	vm := testVirtualMachine()
	root := RootDiskName(vm.ID, vm.RootDiskGeneration)
	made := func(name, phase string) runtime.Object {
		return moveObject("cdi.kubevirt.io/v1beta1", "DataVolume", name, nil, map[string]any{"phase": phase})
	}
	object := func(strategy, printable string) runtime.Object {
		return parsed(t, `{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachine","metadata":{"name":"`+vm.ID+`","namespace":"fjord-vms"},
			"spec":{"runStrategy":"`+strategy+`","template":{"spec":{"volumes":[{"name":"rootdisk","dataVolume":{"name":"`+root+`"}},{"name":"init","cloudInitNoCloud":{}},
			{"name":"gone","dataVolume":{"name":"gone"}},{"name":"vol-1","persistentVolumeClaim":{"claimName":"data-1","hotpluggable":true}},
			{"name":"cdrom-0","dataVolume":{"name":"iso-0"}},{"name":"cdrom-media","dataVolume":{"name":"iso-m"}}]}}},"status":{"printableStatus":"`+printable+`"}}`)
	}
	failedInstance := moveObject("kubevirt.io/v1", "VirtualMachineInstance", vm.ID, nil, map[string]any{"phase": "Failed"})
	for name, c := range map[string]struct {
		objects []runtime.Object
		kind    string // of the failed disk
		status  string
		shown   bool // on the VM's page
	}{
		"all made":                     {[]runtime.Object{object("Always", "Running"), made(root, "Succeeded"), made("data-1", "Succeeded")}, "", "Running", false},
		"one is being made":            {[]runtime.Object{object("Always", "Provisioning"), made(root, "Succeeded"), made("data-1", "ImportInProgress")}, "", "Provisioning", false},
		"another VM's":                 {[]runtime.Object{object("Always", "Running"), made(root, "Succeeded"), made("other", "Failed")}, "", "Running", false},
		"a volume":                     {[]runtime.Object{object("Always", "DataVolumeError"), failedInstance, made(root, "Succeeded"), made("data-1", "Failed")}, domain.DiskVolume, "Failed", true},
		"while it runs":                {[]runtime.Object{object("Always", "Running"), made(root, "Succeeded"), made("data-1", "Failed")}, domain.DiskVolume, "Running", false},
		"while it is off":              {[]runtime.Object{object("Halted", "DataVolumeError"), made(root, "Succeeded"), made("data-1", "Failed")}, domain.DiskVolume, "Stopped", false},
		"an ISO":                       {[]runtime.Object{object("Always", "DataVolumeError"), failedInstance, made(root, "Succeeded"), made("iso-0", "Failed")}, domain.DiskInstallISO, "Failed", true},
		"an ISO in the drive":          {[]runtime.Object{object("Always", "DataVolumeError"), failedInstance, made(root, "Succeeded"), made("iso-m", "Failed")}, domain.DiskMedia, "Failed", true},
		"the root disk":                {[]runtime.Object{object("Always", "DataVolumeError"), made(root, "Failed")}, domain.DiskRoot, "Failed", true},
		"off, with an ISO that failed": {[]runtime.Object{object("Halted", "Stopped"), made(root, "Succeeded"), made(CDROMName(vm.ID, 0), "Failed")}, "", "Stopped", false},
		"no VM":                        {nil, "", "Missing", false},
	} {
		t.Run(name, func(t *testing.T) {
			reader := NewStatusReader("fjord-vms", "", dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{{Version: "v1", Resource: "events"}: "EventList"}, c.objects...))
			disk, err := reader.FailedDisk(context.Background(), vm.ID)
			if err != nil || (disk == nil) != (c.kind == "") || disk != nil && disk.Kind != c.kind {
				t.Errorf("%+v %v", disk, err)
			}
			detail, err := reader.GetVirtualMachineDetail(context.Background(), vm)
			if err != nil || detail.RuntimeStatus != c.status || (detail.FailedDisk != nil) != c.shown {
				t.Errorf("on its page: %s %+v %v", detail.RuntimeStatus, detail.FailedDisk, err)
			}
			vm := vm
			vm.InstallISOAttached = true // the copy is not there, or its state is what the disk says
			if detail, err := reader.GetVirtualMachineDetail(context.Background(), vm); err != nil || detail.RuntimeStatus != c.status {
				t.Errorf("on the page of one installed from an ISO: %s %v", detail.RuntimeStatus, err)
			}
			if status, err := reader.GetVirtualMachineStatus(context.Background(), vm); err != nil || status != c.status {
				t.Errorf("status %s %v", status, err)
			}
		})
	}
}
