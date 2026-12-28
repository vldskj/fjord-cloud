package kubevirt

import (
	"context"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Volume statuses as the API reports them.
const (
	VolumeCreating  = "Creating"
	VolumeAvailable = "Available"
	VolumeAttaching = "Attaching"
	VolumeInUse     = "InUse"
	VolumeDetaching = "Detaching"
	VolumeFailed    = "Failed"
	VolumeMissing   = "Missing"
	VolumeReverting = "Reverting"
)

// How the disk a revert makes has turned out, in VolumeState.Revert; empty while it is still being made.
const (
	RevertSucceeded = "Succeeded"
	RevertFailed    = "Failed"
)

// VolumeState is a volume's status worked out from the cluster, with the cluster's reason when it failed or
// is stuck.
type VolumeState struct {
	Status  string
	Message string
	// Revert says how a revert's new disk turned out, for the caller to finish or end the revert.
	Revert string
	// Growing says the volume's disk asks for less than its size, or has been given less than it asks for;
	// GrowMessage is what the cluster says against it, if anything. The size the guest sees cannot be read: KubeVirt
	// grows a disk no further than its storage has room for.
	Growing     bool
	GrowMessage string
	// GrowthUnread says that a part of what tells whether the disk grows could not be read, so Growing may be missing.
	GrowthUnread bool
	// StaleDisks are the generations of disks the volume has in the cluster but neither uses nor is making:
	// an old disk whose removal failed, or the disk of a revert the cluster refused halfway.
	StaleDisks []int
}

// VolumeStates works out the status of each volume, keyed by volume ID. It lists the namespace's volume
// DataVolumes and VMIs once, however many volumes are asked about.
func (r *StatusReader) VolumeStates(ctx context.Context, volumes []domain.Volume) (map[string]VolumeState, error) {
	dvs, err := r.client.Resource(schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}).
		Namespace(r.namespace).List(ctx, v1.ListOptions{LabelSelector: "fjord-cloud.io/volume"})
	if err != nil {
		return nil, err
	}
	vmiList, err := r.client.Resource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}).
		Namespace(r.namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		return nil, err
	}
	byName := map[string]*unstructured.Unstructured{}
	byVolume := map[string][]string{} // volume label hash -> DataVolume names
	for i := range dvs.Items {
		byName[dvs.Items[i].GetName()] = &dvs.Items[i]
		hash := dvs.Items[i].GetLabels()["fjord-cloud.io/volume"]
		byVolume[hash] = append(byVolume[hash], dvs.Items[i].GetName())
	}
	vmis := make([]*unstructured.Unstructured, len(vmiList.Items))
	for i := range vmiList.Items {
		vmis[i] = &vmiList.Items[i]
	}
	vmList, err := r.client.Resource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}).
		Namespace(r.namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		return nil, err
	}
	vms := make([]*unstructured.Unstructured, len(vmList.Items))
	for i := range vmList.Items {
		vms[i] = &vmList.Items[i]
	}
	claimByName, growable, growableKnown, overhead, overheadKnown := r.volumeGrowthReads(ctx)
	states := make(map[string]VolumeState, len(volumes))
	for _, v := range volumes {
		var st VolumeState
		if v.RevertingTo != "" {
			st = revertState(byName[VolumeClaimName(v.ID, v.RevertDisk)])
		} else {
			st = volumeState(v, byName[VolumeClaimName(v.ID, v.DiskGeneration)], vmis, vms)
		}
		if pvc, ok := claimByName[VolumeClaimName(v.ID, v.DiskGeneration)]; ok {
			if growable {
				st.Growing, st.GrowMessage = diskGrowth(v, pvc, overhead, overheadKnown)
			} else if growing, message := claimGrowth(v.SizeBytes, pvc); growing {
				// Grown in the database while disks could grow, and not since: the claim asks for less than the size
				// even without the room CDI adds, which a change of that room cannot make it do, or has not been
				// given what it asks for.
				st.Growing, st.GrowMessage = true, message
				if message == "" && growableKnown {
					st.GrowMessage = notGrownMessage
				}
			}
		}
		st.GrowthUnread = claimByName == nil || !growableKnown || growable && !overheadKnown
		st.StaleDisks = staleDisks(v, byVolume[volumeHash(v.ID)])
		states[v.ID] = st
	}
	return states, nil
}

// staleDisks picks, from the names of a volume's DataVolumes, the generations it neither uses nor is making.
func staleDisks(v domain.Volume, names []string) []int {
	current := VolumeClaimName(v.ID, v.DiskGeneration)
	if !slices.Contains(names, current) {
		if len(names) > 0 {
			keptDisks.note(v.ID, "its current disk "+current+" is not there; no other disk of it is taken for stale")
		}
		return nil
	}
	var stale []int
	for _, name := range names {
		generation, ok := claimGeneration(v.ID, name)
		if !ok || generation == v.DiskGeneration || (v.RevertingTo != "" && generation == v.RevertDisk) {
			continue
		}
		if generation > max(v.DiskGeneration, v.RevertDisk) {
			keptDisks.note(name, "numbered past what the database knows of "+v.ID+"; left as it is")
			continue
		}
		stale = append(stale, generation)
	}
	sort.Ints(stale)
	return stale
}

// claimGeneration reads the generation back from a disk name VolumeClaimName made.
func claimGeneration(volumeID string, name string) (int, bool) {
	if name == VolumeClaimName(volumeID, 0) {
		return 0, true
	}
	rest, ok := strings.CutPrefix(name, volumeID+"-volume-r")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 || VolumeClaimName(volumeID, n) != name {
		return 0, false
	}
	return n, true
}

// revertState is the status of a volume being reverted, from the new disk the revert is making. A disk not
// listed yet is still being made.
func revertState(dv *unstructured.Unstructured) VolumeState {
	if dv == nil {
		return VolumeState{Status: VolumeReverting}
	}
	switch statusField(dv, "phase") {
	case "Succeeded":
		return VolumeState{Status: VolumeReverting, Revert: RevertSucceeded}
	case "Failed":
		return VolumeState{Status: VolumeReverting, Revert: RevertFailed, Message: conditionMessage(dv)}
	}
	// CDI waits without failing when it cannot copy, for instance when the snapshot is gone; its reason
	// shows so the user knows to cancel.
	return VolumeState{Status: VolumeReverting, Message: conditionMessage(dv)}
}

// volumeState works out one volume's status from its DataVolume and the namespace's VMIs.
func volumeState(v domain.Volume, dv *unstructured.Unstructured, vmis, vms []*unstructured.Unstructured) VolumeState {
	disk := volumeDiskName(v.ID)
	// A VM still using a volume the database records as detached comes first, even when the disk the database names
	// is not there: after a restored backup the VM can be using a disk the database does not know.
	if v.VMID == "" {
		// The console reads the VM out of these two messages (volumeMessage in volumeParts.tsx).
		for _, vmi := range vmis {
			if _, ok := hotplugStatus(vmi, disk); ok {
				return VolumeState{Status: VolumeDetaching, Message: "virtual machine " + vmi.GetName() + " still uses it"}
			}
		}
		for _, vm := range vms {
			if specHasVolume(vm, disk) {
				return VolumeState{Status: VolumeDetaching, Message: "virtual machine " + vm.GetName() + " still has it"}
			}
		}
	}
	if dv == nil {
		return VolumeState{Status: VolumeMissing}
	}
	switch phase := statusField(dv, "phase"); phase {
	case "Succeeded":
	case "Failed":
		return VolumeState{Status: VolumeFailed, Message: conditionMessage(dv)}
	default:
		return VolumeState{Status: VolumeCreating}
	}
	if v.VMID == "" {
		return VolumeState{Status: VolumeAvailable}
	}
	for _, vmi := range vmis {
		if vmi.GetName() != v.VMID {
			continue
		}
		st, ok := hotplugStatus(vmi, disk)
		if !ok {
			return VolumeState{Status: VolumeAttaching}
		}
		phase, _ := st["phase"].(string)
		message, _ := st["message"].(string)
		switch {
		case phase == "Ready":
			return VolumeState{Status: VolumeInUse}
		case strings.Contains(strings.ToLower(phase), "fail"):
			return VolumeState{Status: VolumeFailed, Message: message}
		default:
			return VolumeState{Status: VolumeAttaching, Message: message}
		}
	}
	// A stopped VM has no VMI; the volume is in its spec and attaches when it starts.
	return VolumeState{Status: VolumeInUse}
}

// specHasVolume says whether a VirtualMachine's spec has the volume named disk.
func specHasVolume(vm *unstructured.Unstructured, disk string) bool {
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	return hasNamed(volumes, disk)
}

func hotplugStatus(vmi *unstructured.Unstructured, disk string) (map[string]any, bool) {
	list, _, _ := unstructured.NestedSlice(vmi.Object, "status", "volumeStatus")
	for _, item := range list {
		if m, ok := item.(map[string]any); ok && m["name"] == disk {
			return m, true
		}
	}
	return nil, false
}

func conditionMessage(obj *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok {
			if msg, _ := m["message"].(string); msg != "" && m["status"] != "True" {
				return msg
			}
		}
	}
	return ""
}

// VMDiskStates tells the disks of a VM made from a backup, in the backup's order: its root disk, then each of
// volumes. Each is Available once made, Creating while being made, Failed, or Missing; whether the VM uses them is
// for VirtualMachineHalted to tell.
func (r *StatusReader) VMDiskStates(ctx context.Context, vm domain.VirtualMachine, volumes []domain.Volume) ([]VolumeState, error) {
	dvs, err := r.client.Resource(schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}).
		Namespace(r.namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		return nil, err
	}
	byName := map[string]*unstructured.Unstructured{}
	for i := range dvs.Items {
		byName[dvs.Items[i].GetName()] = &dvs.Items[i]
	}
	names := []string{RootDiskName(vm.ID, vm.RootDiskGeneration)}
	for _, v := range volumes {
		names = append(names, VolumeClaimName(v.ID, v.DiskGeneration))
	}
	states := make([]VolumeState, len(names))
	for i, name := range names {
		dv := byName[name]
		switch {
		case dv == nil:
			states[i] = VolumeState{Status: VolumeMissing}
		case statusField(dv, "phase") == "Succeeded":
			states[i] = VolumeState{Status: VolumeAvailable}
		case statusField(dv, "phase") == "Failed":
			states[i] = VolumeState{Status: VolumeFailed, Message: conditionMessage(dv)}
		default:
			states[i] = VolumeState{Status: VolumeCreating}
		}
	}
	return states, nil
}

// volumeGrowthReads reads what tells how volumes' disks grow, within a short time of its own: their claims, whether
// disks can grow and the room CDI leaves for the file system. When the claims cannot be read none is returned, and
// the volumes show as they would without growing.
func (r *StatusReader) volumeGrowthReads(ctx context.Context) (claims map[string]map[string]any, growable, growableKnown bool, overhead float64, overheadKnown bool) {
	growable, overhead, overheadErr, err := r.growthSettings(ctx)
	growableKnown = err == nil
	if err != nil {
		log.Printf("volume states: %v; growing disks are not told", err)
		growable = false
	}
	if overheadErr != nil && growable {
		log.Printf("volume states: %v; a disk asking for less than its size is taken for grown", overheadErr)
	}
	readCtx, cancel := context.WithTimeout(ctx, growthReadTimeout)
	defer cancel()
	list, err := r.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}).
		Namespace(r.namespace).List(readCtx, v1.ListOptions{})
	if err != nil {
		log.Printf("volume states: read claims: %v; growing disks are not told", err)
		return nil, false, false, 0, false
	}
	claims = make(map[string]map[string]any, len(list.Items))
	for i := range list.Items {
		claims[list.Items[i].GetName()] = list.Items[i].Object
	}
	return claims, growable, growableKnown, overhead, overheadErr == nil
}
