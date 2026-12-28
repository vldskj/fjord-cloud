package kubevirt

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// MediaDrive says whether the VM has the drive, and the number of the copy the VM has in it; 0 when it holds none. A
// VM made before the drive has none until its first ISO goes in while it is stopped: adding a drive to a running VM
// takes a restart.
func (p *Provisioner) MediaDrive(ctx context.Context, vm domain.VirtualMachine) (drive bool, holds int, err error) {
	if p == nil || p.applier == nil {
		return false, 0, errors.New("kubevirt applier is not configured")
	}
	err = p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		spec := templateSpec(obj)
		disks, _ := spec["domain"].(map[string]any)["devices"].(map[string]any)["disks"].([]any)
		drive = hasNamed(disks, mediaDisk)
		for _, v := range asSlice(spec["volumes"]) {
			if m, _ := v.(map[string]any); m["name"] == mediaDisk {
				src, _ := m["dataVolume"].(map[string]any)
				name, _ := src["name"].(string)
				holds, _ = mediaGeneration(vm.ID, name)
			}
		}
		return false
	})
	return drive, holds, err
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
	meta := dv["metadata"].(map[string]any)
	meta["name"] = MediaName(vm.ID, generation)
	labels, _ := meta["labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
		meta["labels"] = labels
	}
	labels[mediaCopyLabel] = "true"
	annotations, _ := meta["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		meta["annotations"] = annotations
	}
	for k, v := range mediaMarks(vm, generation) {
		annotations[k] = v
	}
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

// DeleteMedia deletes copies the VM's drive held, reading the namespace once for them all.
func (p *Provisioner) DeleteMedia(ctx context.Context, vm domain.VirtualMachine, generations []int) error {
	return p.deleteMediaCopies(ctx, vm, generations)
}

// deleteMediaCopies deletes these copies of the VM's drive, reading the namespace once. Only what says it is this VM's
// copy of that number goes: a disk of the name made by something else, or for a VM of the same name before this one,
// is left as it is and logged. A claim is the copy's when it is marked, or its DataVolume is.
func (p *Provisioner) deleteMediaCopies(ctx context.Context, vm domain.VirtualMachine, generations []int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	if len(generations) == 0 {
		return nil
	}
	byName := func(apiVersion, kind string) (map[string]map[string]any, error) {
		objects, err := p.applier.List(ctx, apiVersion, kind, p.namespace, "")
		if err != nil {
			return nil, err
		}
		out := map[string]map[string]any{}
		for _, obj := range objects {
			out[nameOf(obj)] = obj
		}
		return out, nil
	}
	dvs, err := byName("cdi.kubevirt.io/v1beta1", "DataVolume")
	if err != nil {
		return err
	}
	claims, err := byName("v1", "PersistentVolumeClaim")
	if err != nil {
		return err
	}
	var errs []error
	for _, generation := range generations {
		name := MediaName(vm.ID, generation)
		dv, claim := dvs[name], claims[name]
		dvOurs, claimOurs, kept := mediaCopyToDelete(dv, claim, vm, generation)
		if kept {
			keptDisks.note(name, "is not marked as "+vm.ID+"'s ISO copy "+strconv.Itoa(generation)+"; left as it is")
			continue
		}
		// Each is deleted only while it is still the object that was read; one put in its place meanwhile stays.
		deleteRead := func(apiVersion, kind string, read map[string]any) {
			meta := map[string]any{"name": name, "namespace": p.namespace}
			if uid, _, _ := unstructured.NestedString(read, "metadata", "uid"); uid != "" {
				meta["uid"] = uid
			}
			err := p.applier.Delete(ctx, map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta})
			if apierrors.IsConflict(err) {
				keptDisks.note(name, "its "+kind+" was replaced after it was read as "+vm.ID+"'s ISO copy; left as it is")
				return
			}
			errs = append(errs, err)
		}
		if dvOurs {
			deleteRead("cdi.kubevirt.io/v1beta1", "DataVolume", dv)
		}
		if claimOurs {
			deleteRead("v1", "PersistentVolumeClaim", claim)
		}
	}
	return errors.Join(errs...)
}

// mediaCopyToDelete says which of a copy's DataVolume and claim, either of which may be nil, a delete of the VM's copy
// deletes, and so waits for: both of what is there, when all of it is marked as this VM's copy of this number. When any
// of it is not, kept is set and nothing is: a disk of the name that is not ours is left whole.
func mediaCopyToDelete(dv, claim map[string]any, vm domain.VirtualMachine, generation int) (dvOurs, claimOurs, kept bool) {
	dvOurs, claimOurs = mediaCopyOurs(dv, claim, vm, generation)
	if dv != nil && !dvOurs || claim != nil && !claimOurs {
		return false, false, true
	}
	return dvOurs, claimOurs, false
}

// mediaCopyOurs says which of a copy's DataVolume and claim, either of which may be nil, are marked as this VM's copy
// of this number: the claim also when its DataVolume is, and owns it.
func mediaCopyOurs(dv, claim map[string]any, vm domain.VirtualMachine, generation int) (dvOurs, claimOurs bool) {
	dvOurs = dv != nil && isMediaCopy(dv, vm, generation)
	claimOurs = claim != nil && (isMediaCopy(claim, vm, generation) || dvOurs && ownedByDataVolume(claim, MediaName(vm.ID, generation)))
	return dvOurs, claimOurs
}

// What marks a copy of an ISO in a VM's drive as that VM's: a label to find copies by, and annotations naming the VM,
// when it was made, and the copy's number.
const (
	mediaCopyLabel            = "fjord-cloud.io/media-copy"
	mediaOfAnnotation         = "fjord-cloud.io/media-of"
	mediaGenerationAnnotation = "fjord-cloud.io/media-generation"
	mediaVMCreatedAnnotation  = "fjord-cloud.io/vm-created-at"
)

func mediaMarks(vm domain.VirtualMachine, generation int) map[string]string {
	return map[string]string{
		mediaOfAnnotation:         vm.ID,
		mediaGenerationAnnotation: strconv.Itoa(generation),
		mediaVMCreatedAnnotation:  vm.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// isMediaCopy says whether obj is marked as this VM's copy of this number.
func isMediaCopy(obj map[string]any, vm domain.VirtualMachine, generation int) bool {
	meta, _ := obj["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	for k, v := range mediaMarks(vm, generation) {
		if got, _ := annotations[k].(string); got != v {
			return false
		}
	}
	return true
}

// ownedByDataVolume says whether a claim belongs to the DataVolume of that name, as CDI makes it.
func ownedByDataVolume(claim map[string]any, name string) bool {
	meta, _ := claim["metadata"].(map[string]any)
	owners, _ := meta["ownerReferences"].([]any)
	for _, o := range owners {
		if m, _ := o.(map[string]any); m["kind"] == "DataVolume" && m["name"] == name {
			return true
		}
	}
	return false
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
	// Held are the generations of old copies the VM or its instance still has: the one an insert recorded as failed
	// and put back may have reached the VM after all. They are not deleted.
	Held []int
	// Cleared says that no copy numbered up to the newest the database knows is in the cluster, but the one the
	// database holds in the drive and disks that were in the way of a copy.
	Cleared bool
}

// MediaStates reads the drives of these VMs, keyed by VM ID, listing the namespace once for each kind.
func (r *StatusReader) MediaStates(ctx context.Context, vms []domain.VirtualMachine) (map[string]MediaState, error) {
	states := make(map[string]MediaState, len(vms))
	if r == nil || r.client == nil || len(vms) == 0 {
		return states, nil
	}
	if len(vms) == 1 {
		st, err := r.mediaStateByName(ctx, vms[0])
		if err != nil {
			return nil, err
		}
		states[vms[0].ID] = st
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

var (
	gvrMediaDV  = schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}
	gvrMediaPVC = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	gvrMediaVM  = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}
	gvrMediaVMI = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}
)

// mediaStateByName reads one VM's drive by name, as its detail does, without listing the namespace: the VM, its
// instance, and the copies that can be there, those after the last one known cleared and the one in the drive.
func (r *StatusReader) mediaStateByName(ctx context.Context, vm domain.VirtualMachine) (MediaState, error) {
	get := func(gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
		obj, err := r.client.Resource(gvr).Namespace(r.namespace).Get(ctx, name, v1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return obj, err
	}
	obj, err := get(gvrMediaVM, vm.ID)
	if err != nil {
		return MediaState{}, err
	}
	vmi, err := get(gvrMediaVMI, vm.ID)
	if err != nil {
		return MediaState{}, err
	}
	dvs, claims := map[string]*unstructured.Unstructured{}, map[string]*unstructured.Unstructured{}
	generations := []int{}
	for generation := vm.MediaCleared + 1; generation <= vm.MediaNewest; generation++ {
		generations = append(generations, generation)
	}
	if vm.MediaImageID != "" && vm.MediaGeneration <= vm.MediaCleared {
		generations = append(generations, vm.MediaGeneration)
	}
	for _, generation := range generations {
		name := MediaName(vm.ID, generation)
		for gvr, into := range map[schema.GroupVersionResource]map[string]*unstructured.Unstructured{gvrMediaDV: dvs, gvrMediaPVC: claims} {
			found, err := get(gvr, name)
			if err != nil {
				return MediaState{}, err
			}
			if found != nil {
				into[name] = found
			}
		}
	}
	return mediaState(vm, obj, vmi, dvs, claims), nil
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
	seen, other := map[int]bool{}, false
	for _, byName := range []map[string]*unstructured.Unstructured{dvs, claims} {
		for name := range byName {
			generation, ok := mediaGeneration(vm.ID, name)
			if !ok || (vm.MediaImageID != "" && generation == vm.MediaGeneration) {
				continue
			}
			if generation > vm.MediaNewest {
				keptDisks.note(name, "numbered past what the database knows of "+vm.ID+"; left as it is")
				continue
			}
			if slices.Contains(vm.MediaLeft, generation) {
				keptDisks.note(name, "was in the way of a copy for "+vm.ID+"; left as it is")
				continue
			}
			// What a delete of the copy leaves, as not wholly marked as this VM's, is not waited for either.
			copyName := MediaName(vm.ID, generation)
			if _, _, kept := mediaCopyToDelete(objectOf(dvs[copyName]), objectOf(claims[copyName]), vm, generation); kept {
				keptDisks.note(name, "is not marked as "+vm.ID+"'s ISO copy "+strconv.Itoa(generation)+"; left as it is")
				continue
			}
			other = true
			if seen[generation] {
				continue
			}
			seen[generation] = true
			if held[name] {
				st.Held = append(st.Held, generation)
			} else {
				st.Stale = append(st.Stale, generation)
			}
		}
	}
	sort.Ints(st.Stale)
	sort.Ints(st.Held)
	st.Cleared = !other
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

// objectOf is an object's content, nil for none.
func objectOf(obj *unstructured.Unstructured) map[string]any {
	if obj == nil {
		return nil
	}
	return obj.Object
}
