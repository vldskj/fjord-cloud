package kubevirt

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A VM made from a backup has a blank root disk of the backed-up size and stays stopped, so the line can fill its
// disks before it first boots. It gets no first-boot setup, even when asked: its disks already went through one, and
// running it again under a new instance ID would set accounts up again and could format its volumes.
func TestVMFromBackupManifest(t *testing.T) {
	image := domain.Image{ID: "platform-win", Status: "Ready", SourceURL: "http://images/win.qcow2"}
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web2", CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 40 << 30,
			OSType: "windows", Firmware: domain.FirmwareEFI, ImageID: image.ID, RestoreState: domain.RestoreQueued},
		Image:        image,
		Volumes:      []domain.Volume{{ID: "platform-data-web2-1a2b3c", SizeBytes: 2 << 30}},
		CloudInit:    &domain.CloudInitConfig{Username: "admin", Password: "x"},
		MountVolumes: true,
		FromBackup:   true,
	}
	r := BuildResources("fjord-vms", "kvirt", plan)
	dv := decoded(t, r.DataVolume)
	if source := at(t, dv, "spec", "source").(map[string]any); len(source) != 1 || source["blank"] == nil {
		t.Fatalf("root disk source %v", source)
	}
	if size := at(t, dv, "spec", "pvc", "resources", "requests", "storage"); size != "40Gi" {
		t.Fatalf("root disk size %v", size)
	}
	vm := decoded(t, r.VirtualMachine)
	if strategy := at(t, vm, "spec", "runStrategy"); strategy != "Halted" {
		t.Fatalf("run strategy %v", strategy)
	}
	raw, _ := json.Marshal(r.VirtualMachine)
	for _, never := range []string{"cloudinitdisk", "cloudInitNoCloud", "mkfs", "userdata"} {
		if strings.Contains(string(raw), never) {
			t.Fatalf("%s in the VM: %s", never, raw)
		}
	}
	if r.FirstBoot != nil {
		t.Fatalf("first boot %v", r.FirstBoot)
	}
	if !strings.Contains(string(raw), "platform-data-web2-1a2b3c") || !strings.Contains(string(raw), `"secureBoot":true`) || !strings.Contains(string(raw), "hyperv") {
		t.Fatalf("its volume or firmware is missing: %s", raw)
	}
}
