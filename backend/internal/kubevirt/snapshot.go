package kubevirt

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Snapshot statuses as the API reports them.
const (
	SnapshotCreating = "Creating"
	SnapshotReady    = "Ready"
	SnapshotFailed   = "Failed"
	SnapshotMissing  = "Missing"
)

var volumeSnapshotGVR = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}

// SnapshotName is the VolumeSnapshot that holds a snapshot.
func SnapshotName(snapshotID string) string {
	return snapshotID + "-snapshot"
}

// BuildVolumeSnapshot builds the CSI VolumeSnapshot of a volume's PVC. An empty class leaves the choice to
// the cluster's default VolumeSnapshotClass.
func BuildVolumeSnapshot(namespace string, className string, s domain.Snapshot) map[string]any {
	source := VolumeClaimName(s.VolumeID, s.VolumeDiskGeneration)
	if s.Source == domain.SnapshotSourceRootDisk {
		source = RootDiskName(s.VMID, s.VMDiskGeneration)
	}
	spec := map[string]any{
		"source": map[string]any{"persistentVolumeClaimName": source},
	}
	if className != "" {
		spec["volumeSnapshotClassName"] = className
	}
	return map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1",
		"kind":       "VolumeSnapshot",
		"metadata": map[string]any{
			"name":      SnapshotName(s.ID),
			"namespace": namespace,
			"labels": map[string]any{
				"app.kubernetes.io/name":       "fjord",
				"app.kubernetes.io/managed-by": "fjord",
				"fjord-cloud.io/project":       s.ProjectID,
				// Label values stop at 63 characters and snapshot IDs can be longer, so the label is a hash.
				"fjord-cloud.io/snapshot": volumeHash(s.ID),
			},
			"annotations": map[string]any{"fjord-cloud.io/snapshot-id": s.ID},
		},
		"spec": spec,
	}
}

// SetSnapshotClass sets the VolumeSnapshotClass snapshots use; empty uses the cluster's default.
func (p *Provisioner) SetSnapshotClass(className string) {
	p.snapshotClass = className
}

func (p *Provisioner) CreateSnapshot(ctx context.Context, s domain.Snapshot) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.Apply(ctx, BuildVolumeSnapshot(p.namespace, p.snapshotClass, s))
}

// DeleteSnapshot deletes a snapshot's VolumeSnapshot; one already gone counts as deleted.
func (p *Provisioner) DeleteSnapshot(ctx context.Context, s domain.Snapshot) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.Delete(ctx, BuildVolumeSnapshot(p.namespace, p.snapshotClass, s))
}

// SnapshotState is a snapshot's status worked out from the cluster.
type SnapshotState struct {
	Status      string
	Message     string
	StoredBytes int64
}

// SnapshotStates works out the status of each snapshot, keyed by snapshot ID, listing the namespace's
// snapshots once.
func (r *StatusReader) SnapshotStates(ctx context.Context, snapshots []domain.Snapshot) (map[string]SnapshotState, error) {
	list, err := r.client.Resource(volumeSnapshotGVR).Namespace(r.namespace).List(ctx, v1.ListOptions{LabelSelector: "fjord-cloud.io/snapshot"})
	if err != nil {
		return nil, err
	}
	byName := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		byName[list.Items[i].GetName()] = &list.Items[i]
	}
	states := make(map[string]SnapshotState, len(snapshots))
	for _, s := range snapshots {
		states[s.ID] = snapshotState(byName[SnapshotName(s.ID)])
	}
	return states, nil
}

func snapshotState(obj *unstructured.Unstructured) SnapshotState {
	if obj == nil {
		return SnapshotState{Status: SnapshotMissing}
	}
	if msg, found, _ := unstructured.NestedString(obj.Object, "status", "error", "message"); found && msg != "" {
		return SnapshotState{Status: SnapshotFailed, Message: msg}
	}
	if ready, _, _ := unstructured.NestedBool(obj.Object, "status", "readyToUse"); !ready {
		return SnapshotState{Status: SnapshotCreating}
	}
	st := SnapshotState{Status: SnapshotReady}
	if size, found, _ := unstructured.NestedString(obj.Object, "status", "restoreSize"); found {
		if q, err := resource.ParseQuantity(size); err == nil {
			st.StoredBytes = q.Value()
		}
	}
	return st
}

// VirtualMachineHalted says whether a VM is stopped by its user: run strategy Halted, acted on by KubeVirt
// (haltActedOn), and no VMI. A VM whose strategy is Always but whose VMI is briefly gone does not count, as KubeVirt
// starts it again by itself, nor does one with a start still asked for, which KubeVirt sets back to Always. A VM
// missing from the cluster cannot run, so it counts as halted.
func (r *StatusReader) VirtualMachineHalted(ctx context.Context, vmID string) (bool, error) {
	vm, err := r.get(ctx, schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, vmID)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if strategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy"); strategy != "Halted" {
		return false, nil
	}
	if !haltActedOn(vm) {
		return false, nil
	}
	requests, _, _ := unstructured.NestedSlice(vm.Object, "status", "stateChangeRequests")
	for _, request := range requests {
		if request, ok := request.(map[string]any); ok && request["action"] == "Start" {
			return false, nil
		}
	}
	_, err = r.get(ctx, schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}, vmID)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// haltActedOn says whether KubeVirt's controller has acted on a VM's run strategy Halted: until it has, it may still
// be making a VMI under the strategy it acted on before, which it then deletes. It keeps the strategy it acted on in
// status.runStrategy once the VM has had a VMI (kubevirt v1.9.1 pkg/virt-controller/watch/vm/vm.go:2499-2503). One
// that has had none keeps none: then what it printed tells that it means to start none, as with no VMI it prints
// Stopped only when it expects none (vm.go:2600-2606), and makes none while a disk is not ready (vm.go:3308-3314).
func haltActedOn(vm *unstructured.Unstructured) bool {
	acted, _, _ := unstructured.NestedString(vm.Object, "status", "runStrategy")
	if acted != "" {
		return acted == "Halted"
	}
	switch printable, _, _ := unstructured.NestedString(vm.Object, "status", "printableStatus"); printable {
	case "Stopped", "Provisioning", "DataVolumeError", "ErrorPvcNotFound":
		return true
	}
	return false
}

// SnapshotsSupported says whether the cluster serves VolumeSnapshots: a list answering "not found" means
// the snapshot CRDs are not installed.
func (r *StatusReader) SnapshotsSupported(ctx context.Context) (bool, error) {
	_, err := r.client.Resource(volumeSnapshotGVR).Namespace(r.namespace).List(ctx, v1.ListOptions{Limit: 1})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}
