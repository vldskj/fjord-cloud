package kubevirt

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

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

func metadataOf(obj map[string]any, key string) map[string]any {
	meta, _ := obj["metadata"].(map[string]any)
	values, _ := meta[key].(map[string]any)
	return values
}

func nameOf(obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return name
}

// volumeDisksIn names the objects that are disks of volume v: labelled with its hash, named as one of its disks,
// and not recorded as another volume's. A claim CDI made may lack the annotation.
func volumeDisksIn(v domain.Volume, objects []map[string]any) []string {
	var names []string
	for _, obj := range objects {
		name := nameOf(obj)
		if metadataOf(obj, "labels")["fjord-cloud.io/volume"] != volumeHash(v.ID) {
			continue
		}
		if _, ok := diskNumber(name, VolumeClaimName(v.ID, 0)); !ok {
			continue
		}
		if id, ok := metadataOf(obj, "annotations")["fjord-cloud.io/volume-id"]; ok && id != v.ID {
			continue
		}
		names = append(names, name)
	}
	return names
}

// rootDisksIn names the objects that are root disks of vm: named as one of them, and labelled or annotated with
// the VM's ID.
func rootDisksIn(vm domain.VirtualMachine, objects []map[string]any) []string {
	var names []string
	for _, obj := range objects {
		name := nameOf(obj)
		if _, ok := diskNumber(name, RootDiskName(vm.ID, 0)); !ok {
			continue
		}
		if metadataOf(obj, "labels")["fjord-cloud.io/vm-id"] != vm.ID && metadataOf(obj, "annotations")["fjord-cloud.io/vm-id"] != vm.ID {
			continue
		}
		names = append(names, name)
	}
	return names
}

// diskSelector picks out a volume's disks, and managedSelector every disk Fjord Cloud made.
func diskSelector(v domain.Volume) string { return "fjord-cloud.io/volume=" + volumeHash(v.ID) }

const managedSelector = "app.kubernetes.io/managed-by=fjord"

// listDisks lists the DataVolumes and claims that match selector.
func (p *Provisioner) listDisks(ctx context.Context, selector string) ([]map[string]any, error) {
	dvs, err := p.applier.List(ctx, "cdi.kubevirt.io/v1beta1", "DataVolume", p.namespace, selector)
	if err != nil {
		return nil, err
	}
	pvcs, err := p.applier.List(ctx, "v1", "PersistentVolumeClaim", p.namespace, selector)
	return append(dvs, pvcs...), err
}

// withNames adds names to known, once each, in order.
func withNames(known []string, names []string) []string {
	for _, name := range names {
		if !slices.Contains(known, name) {
			known = append(known, name)
		}
	}
	return known
}
