package kubevirt

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A VM made from a backup has a blank root disk of the backed-up size and stays stopped, so the line can fill its
// disks before it first boots. A Windows one gets no first-boot setup, even when asked: its disks already went through
// one, and running it again would set accounts up again and could format its volumes.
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

// A Linux VM made from a backup has a new network card, and a guest set up by cloud-init found its network by the old
// card's address. It gets a cloud-init disk of a new instance that runs none of cloud-init's modules: cloud-init only
// writes its network again, for the new card; accounts, passwords, keys and the host's keys stay as they were backed
// up, and its volumes are not set up again.
func TestALinuxVMFromBackupFindsItsNetworkAgain(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-db2", CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 20 << 30,
			OSType: "linux", Firmware: domain.FirmwareBIOS, ImageID: "platform-ubuntu", RestoreState: domain.RestoreQueued},
		Image:        domain.Image{ID: "platform-ubuntu", Status: "Ready", SourceURL: "http://images/ubuntu.img"},
		Volumes:      []domain.Volume{{ID: "platform-data-db2-1a2b3c", SizeBytes: 2 << 30}},
		CloudInit:    &domain.CloudInitConfig{Username: "admin", Password: "secret-word", SSHPublicKey: "ssh-ed25519 AAAA key"},
		MountVolumes: true,
		FromBackup:   true,
	}
	r := BuildResources("fjord-vms", "kvirt", plan)
	if r.FirstBoot == nil {
		t.Fatal("no cloud-init disk")
	}
	secret, _ := json.Marshal(r.FirstBoot)
	data := at(t, decoded(t, r.FirstBoot), "stringData").(map[string]any)
	if len(data) != 1 || data["userdata"] != newInstanceUserData {
		t.Fatalf("its data %v", data)
	}
	for _, never := range []string{"admin", "secret-word", "ssh-ed25519", "mkfs", "networkdata"} {
		if strings.Contains(string(secret), never) {
			t.Fatalf("%s in its cloud-init disk: %s", never, secret)
		}
	}
	// Only what runs at every boot of the VM backed up, and changes none of the above: the root partition and its file
	// system grow with the disk, and the user's own scripts for each boot run.
	for _, list := range []string{"cloud_init_modules: [growpart, resizefs]", "cloud_config_modules: []", "cloud_final_modules: [scripts_per_boot]"} {
		if !strings.Contains(newInstanceUserData, list) {
			t.Fatalf("%s missing: %s", list, newInstanceUserData)
		}
	}
	vm, _ := json.Marshal(r.VirtualMachine)
	if !strings.Contains(string(vm), "cloudinitdisk") || !strings.Contains(string(vm), r.FirstBoot["metadata"].(map[string]any)["name"].(string)) {
		t.Fatalf("the disk is not in the VM: %s", vm)
	}
	if strategy := at(t, decoded(t, r.VirtualMachine), "spec", "runStrategy"); strategy != "Halted" {
		t.Fatalf("run strategy %v", strategy)
	}
}

// A VM made from a backup has the name its guest had, which cloud-init then leaves as it is. One that is no host name
// is not given: KubeVirt would refuse the VM.
func TestAVMFromBackupHasItsGuestsName(t *testing.T) {
	for _, c := range []struct{ name, want string }{{"platform-db", "platform-db"}, {"", ""}, {"ends-", ""}, {strings.Repeat("a", 64), ""}} {
		plan := domain.VirtualMachineProvisioningPlan{
			VirtualMachine: domain.VirtualMachine{ID: "platform-db2", CPU: 1, MemoryBytes: 1 << 30, RootDiskBytes: 1 << 30,
				OSType: "linux", Firmware: domain.FirmwareBIOS, GuestHostname: c.name},
			FromBackup: true,
		}
		spec := at(t, decoded(t, BuildResources("fjord-vms", "kvirt", plan).VirtualMachine), "spec", "template", "spec").(map[string]any)
		if got, _ := spec["hostname"].(string); got != c.want {
			t.Fatalf("%q: hostname %q", c.name, got)
		}
	}
}
