package kubevirt

import (
	"context"
	"log"
	"strconv"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// fjordSelector picks out what Fjord Cloud made. CDI sets managed-by on the claims it makes, so the name it is.
const fjordSelector = "app.kubernetes.io/name=fjord"

// diskNumber returns n when name is disk n of base: base itself for 0, base+"-r<n>" for n of 1 or more.
func diskNumber(name, base string) (int, bool) {
	if name == base {
		return 0, true
	}
	digits, ok := strings.CutPrefix(name, base+"-r")
	if !ok || digits == "" || digits[0] == '0' {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil && strconv.Itoa(n) == digits
}

// VolumeDisksUnknown names, as "kind name" with when and from what it was made, the disks of volume v in the cluster numbered past what the database
// knows, which deleting the volume leaves: after a restored backup one may be what a VM still uses. It logs them
// for a person to look at. A listing that fails is logged and names none.
func (p *Provisioner) VolumeDisksUnknown(ctx context.Context, v domain.Volume) []string {
	return p.disksUnknown(ctx, "volume "+v.ID, func(obj map[string]any) bool {
		n, ok := diskNumber(nameOf(obj), VolumeClaimName(v.ID, 0))
		return ok && n > max(v.DiskGeneration, v.RevertDisk) &&
			(metadataOf(obj, "labels")["fjord-cloud.io/volume"] == volumeHash(v.ID) || metadataOf(obj, "annotations")["fjord-cloud.io/volume-id"] == v.ID)
	})
}

// RootDisksUnknown is VolumeDisksUnknown for a VM's root disks.
func (p *Provisioner) RootDisksUnknown(ctx context.Context, vm domain.VirtualMachine) []string {
	return p.disksUnknown(ctx, "vm "+vm.ID, func(obj map[string]any) bool {
		n, ok := diskNumber(nameOf(obj), RootDiskName(vm.ID, 0))
		return ok && n > max(vm.RootDiskGeneration, vm.RevertDisk) &&
			(metadataOf(obj, "labels")["fjord-cloud.io/vm-id"] == vm.ID || metadataOf(obj, "annotations")["fjord-cloud.io/vm-id"] == vm.ID)
	})
}

func (p *Provisioner) disksUnknown(ctx context.Context, of string, unknown func(map[string]any) bool) []string {
	if p == nil || p.applier == nil {
		return nil
	}
	var names []string
	for _, kind := range []struct{ apiVersion, kind string }{{"cdi.kubevirt.io/v1beta1", "DataVolume"}, {"v1", "PersistentVolumeClaim"}} {
		objects, err := p.applier.List(ctx, kind.apiVersion, kind.kind, p.namespace, fjordSelector)
		if err != nil {
			log.Printf("disks: list the disks of %s the database may not know: %v", of, err)
			return nil
		}
		for _, obj := range objects {
			if unknown(obj) {
				names = append(names, describeDisk(kind.kind, obj))
			}
		}
	}
	if len(names) > 0 {
		log.Printf("disks: deleting %s leaves %s, which the database does not know; a person should look at them", of, strings.Join(names, ", "))
	}
	return names
}
