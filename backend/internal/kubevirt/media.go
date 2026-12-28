package kubevirt

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// mediaDisk is a VM's own CD-ROM drive, which an ISO can be put in and taken out of while the VM runs. It is on the
// SATA bus, which guests read without drivers, and has no boot order, so the VM never boots from it.
const mediaDisk = "cdrom-media"

// MediaName is the DataVolume (and claim) of the copy of an ISO a VM's drive holds, numbered by generation.
func MediaName(vmID string, generation int) string {
	return vmID + "-cdrom-media-" + strconv.Itoa(generation)
}

// mediaGeneration reads the generation back from a name MediaName made for this VM.
func mediaGeneration(vmID, name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, vmID+"-cdrom-media-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 || MediaName(vmID, n) != name {
		return 0, false
	}
	return n, true
}

// addMediaDrive gives a VirtualMachine object an empty drive, and its root disk the first boot order so that a VM
// whose disks have none does not try the drive. It reports whether it changed anything.
func addMediaDrive(vm map[string]any) bool {
	spec := templateSpec(vm)
	devices := spec["domain"].(map[string]any)["devices"].(map[string]any)
	disks, _ := devices["disks"].([]any)
	if hasNamed(disks, mediaDisk) {
		return false
	}
	for _, d := range disks {
		if m, ok := d.(map[string]any); ok && m["name"] == "rootdisk" && m["bootOrder"] == nil {
			m["bootOrder"] = int64(1)
		}
	}
	devices["disks"] = append(disks, map[string]any{"name": mediaDisk, "cdrom": map[string]any{"bus": "sata"}})
	return true
}

// MediaDrive says whether the VM has the drive. A VM made before it has none until its first ISO goes in while it is
// stopped: adding a drive to a running VM takes a restart.
func (p *Provisioner) MediaDrive(ctx context.Context, vm domain.VirtualMachine) (bool, error) {
	if p == nil || p.applier == nil {
		return false, errors.New("kubevirt applier is not configured")
	}
	drive := false
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		disks, _ := templateSpec(obj)["domain"].(map[string]any)["devices"].(map[string]any)["disks"].([]any)
		drive = hasNamed(disks, mediaDisk)
		return false
	})
	return drive, err
}

// InsertMedia copies an ISO's cache into the copy of this generation, as an install CD-ROM is made, and has the drive
// hold it, in place of any copy it held, adding the drive to a VM without one. The copy must not be in the cluster
// yet: one of its name was not made for this insert, and is left as it is (ErrMadeElsewhere).
func (p *Provisioner) InsertMedia(ctx context.Context, vm domain.VirtualMachine, iso domain.Image, generation int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	plan := domain.VirtualMachineProvisioningPlan{VirtualMachine: vm}
	dv := buildCDROMDataVolume(p.namespace, p.storageClassName, plan, 0, iso)
	dv["metadata"].(map[string]any)["name"] = MediaName(vm.ID, generation)
	if p.diskAccessMode != "" {
		dv["spec"].(map[string]any)["pvc"].(map[string]any)["accessModes"] = []any{p.diskAccessMode}
	}
	if err := p.createNewDisk(ctx, dv); err != nil {
		return err
	}
	return p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		addMediaDrive(obj)
		spec := templateSpec(obj)
		volumes, _ := spec["volumes"].([]any)
		volumes, _ = withoutNamed(volumes, mediaDisk)
		spec["volumes"] = append(volumes, map[string]any{
			"name":       mediaDisk,
			"dataVolume": map[string]any{"name": MediaName(vm.ID, generation), "hotpluggable": true},
		})
		return true
	})
}

// EjectMedia empties the VM's drive and keeps the drive. The copy stays until the VM has let it go. Doing it again, or
// on a VM gone from the cluster, changes nothing.
func (p *Provisioner) EjectMedia(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		spec := templateSpec(obj)
		volumes, gone := withoutNamed(asSlice(spec["volumes"]), mediaDisk)
		spec["volumes"] = volumes
		return gone
	})
	if errors.Is(err, ErrVirtualMachineNotFound) {
		return nil
	}
	return err
}

// DeleteMedia deletes a copy the VM's drive held.
func (p *Provisioner) DeleteMedia(ctx context.Context, vm domain.VirtualMachine, generation int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.deleteDisk(ctx, MediaName(vm.ID, generation))
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// What a VM's drive shows.
const (
	MediaEmpty     = "Empty"
	MediaInserting = "Inserting"
	MediaInserted  = "Inserted"
	MediaEjecting  = "Ejecting"
	MediaFailed    = "Failed"
)

// MediaState is a VM's drive as the cluster has it: whether the VM has it, what it shows and why, and the copies it
// held that nothing uses any more.
type MediaState struct {
	Drive   bool
	Status  string
	Message string
	// Stale are the generations of copies neither the VM nor its instance has, nor the database holds in the drive.
	Stale []int
}

// MediaStates reads the drives of these VMs, keyed by VM ID, listing the namespace once for each kind.
func (r *StatusReader) MediaStates(ctx context.Context, vms []domain.VirtualMachine) (map[string]MediaState, error) {
	states := make(map[string]MediaState, len(vms))
	if r == nil || r.client == nil || len(vms) == 0 {
		return states, nil
	}
	lists := map[string]map[string]*unstructured.Unstructured{}
	for _, gvr := range []schema.GroupVersionResource{
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"},
		{Version: "v1", Resource: "persistentvolumeclaims"},
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"},
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"},
	} {
		list, err := r.client.Resource(gvr).Namespace(r.namespace).List(ctx, v1.ListOptions{})
		if err != nil {
			return nil, err
		}
		byName := map[string]*unstructured.Unstructured{}
		for i := range list.Items {
			byName[list.Items[i].GetName()] = &list.Items[i]
		}
		lists[gvr.Resource] = byName
	}
	dvs, claims := lists["datavolumes"], lists["persistentvolumeclaims"]
	for _, vm := range vms {
		states[vm.ID] = mediaState(vm, lists["virtualmachines"][vm.ID], lists["virtualmachineinstances"][vm.ID], dvs, claims)
	}
	return states, nil
}

// claimsOf are the DataVolumes and claims an object's volumes name, and, for an instance, those its status has.
func claimsOf(obj *unstructured.Unstructured, specPath ...string) map[string]bool {
	out := map[string]bool{}
	if obj == nil {
		return out
	}
	volumes, _, _ := unstructured.NestedSlice(obj.Object, specPath...)
	for _, v := range volumes {
		m, _ := v.(map[string]any)
		for _, kind := range []string{"dataVolume", "persistentVolumeClaim"} {
			src, _ := m[kind].(map[string]any)
			for _, key := range []string{"name", "claimName"} {
				if name, _ := src[key].(string); name != "" {
					out[name] = true
				}
			}
		}
	}
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "volumeStatus")
	for _, s := range statuses {
		m, _ := s.(map[string]any)
		info, _ := m["persistentVolumeClaimInfo"].(map[string]any)
		if name, _ := info["claimName"].(string); name != "" {
			out[name] = true
		}
	}
	return out
}

// mediaVolume is the copy an object's drive holds, and for an instance the phase its status gives it; empty when
// the drive is empty.
func mediaVolume(obj *unstructured.Unstructured, specPath ...string) (spec, status, phase string) {
	if obj == nil {
		return "", "", ""
	}
	volumes, _, _ := unstructured.NestedSlice(obj.Object, specPath...)
	for _, v := range volumes {
		if m, _ := v.(map[string]any); m["name"] == mediaDisk {
			src, _ := m["dataVolume"].(map[string]any)
			spec, _ = src["name"].(string)
		}
	}
	statuses, _, _ := unstructured.NestedSlice(obj.Object, "status", "volumeStatus")
	for _, s := range statuses {
		if m, _ := s.(map[string]any); m["name"] == mediaDisk {
			info, _ := m["persistentVolumeClaimInfo"].(map[string]any)
			status, _ = info["claimName"].(string)
			phase, _ = m["phase"].(string)
		}
	}
	return spec, status, phase
}

func mediaState(vm domain.VirtualMachine, obj, vmi *unstructured.Unstructured, dvs, claims map[string]*unstructured.Unstructured) MediaState {
	var st MediaState
	if obj != nil {
		disks, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "domain", "devices", "disks")
		st.Drive = hasNamed(disks, mediaDisk)
	}
	inVM, _, _ := mediaVolume(obj, "spec", "template", "spec", "volumes")
	vmiSpec, vmiStatus, phase := mediaVolume(vmi, "spec", "volumes")
	switch {
	case vm.MediaImageID == "" && (vmiSpec != "" || vmiStatus != ""):
		st.Status = MediaEjecting
	case vm.MediaImageID == "":
		st.Status = MediaEmpty
	default:
		st.Status, st.Message = mediaCopyState(vm, inVM, vmi, vmiStatus, phase, dvs, claims)
	}
	// An old copy goes once nothing has it: not the VM, not its instance, in its spec or its status. A VM object not
	// there, being made or deleted, says nothing of what its instance has.
	if obj == nil {
		return st
	}
	held := claimsOf(obj, "spec", "template", "spec", "volumes")
	for name := range claimsOf(vmi, "spec", "volumes") {
		held[name] = true
	}
	seen := map[int]bool{}
	for _, byName := range []map[string]*unstructured.Unstructured{dvs, claims} {
		for name := range byName {
			generation, ok := mediaGeneration(vm.ID, name)
			if !ok || seen[generation] || held[name] || (vm.MediaImageID != "" && generation == vm.MediaGeneration) {
				continue
			}
			if generation > vm.MediaNewest {
				keptDisks.note(name, "numbered past what the database knows of "+vm.ID+"; left as it is")
				continue
			}
			seen[generation] = true
			st.Stale = append(st.Stale, generation)
		}
	}
	sort.Ints(st.Stale)
	return st
}

// mediaCopyState is what a drive the database has an ISO in shows: the copy being made, then going into a running
// VM, then in.
func mediaCopyState(vm domain.VirtualMachine, inVM string, vmi *unstructured.Unstructured, vmiStatus, phase string, dvs, claims map[string]*unstructured.Unstructured) (string, string) {
	name := MediaName(vm.ID, vm.MediaGeneration)
	dv := dvs[name]
	switch {
	case dv == nil && claims[name] == nil:
		return MediaFailed, "the copy of the ISO is not there; put it in again"
	case dv != nil && statusField(dv, "phase") == "Failed":
		return MediaFailed, conditionMessage(dv)
	case dv != nil && statusField(dv, "phase") != "Succeeded":
		return MediaInserting, conditionMessage(dv)
	case inVM != name:
		return MediaFailed, "the drive does not hold the copy; put the ISO in again"
	case vmi != nil && (vmiStatus != name || phase != "Ready"):
		return MediaInserting, ""
	}
	return MediaInserted, ""
}
