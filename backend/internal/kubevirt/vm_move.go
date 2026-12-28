package kubevirt

import (
	"context"
	"maps"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var vmMigrations = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstancemigrations"}

// migrationJobLabel is on the pod KubeVirt makes for a VM on the node it goes to, with the migration's UID.
const migrationJobLabel = "kubevirt.io/migrationJobUID"

// VMMover moves running VMs to other nodes, each move as the VirtualMachineInstanceMigration with its ID.
type VMMover struct {
	namespace string
	client    dynamic.Interface
}

func NewVMMover(namespace string, client dynamic.Interface) *VMMover {
	return &VMMover{namespace: namespace, client: client}
}

// NewDynamicVMMover builds a VMMover from a kubeconfig, or in-cluster config when empty.
func NewDynamicVMMover(namespace, kubeconfigPath string) (*VMMover, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewVMMover(namespace, client), nil
}

// Ask asks the cluster to move a VM. Asking again changes nothing. The migration goes with the VM's instance, as
// nothing else clears away one whose VM was deleted meanwhile.
func (v *VMMover) Ask(ctx context.Context, move domain.VMMove) error {
	vmi, err := v.client.Resource(vmInstances).Namespace(v.namespace).Get(ctx, move.VMID, metav1.GetOptions{})
	if err != nil {
		return err
	}
	spec := map[string]any{"vmiName": move.VMID}
	if move.ChosenHost != "" {
		spec["addedNodeSelector"] = map[string]any{"kubernetes.io/hostname": move.ChosenHost}
	}
	_, err = v.client.Resource(vmMigrations).Namespace(v.namespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachineInstanceMigration",
		"metadata": map[string]any{
			"name": move.ID, "namespace": v.namespace,
			"labels": map[string]any{"app.kubernetes.io/managed-by": "fjord-cloud", "fjord-cloud.io/project": move.ProjectID},
			"ownerReferences": []any{map[string]any{
				"apiVersion": vmi.GetAPIVersion(), "kind": vmi.GetKind(), "name": vmi.GetName(), "uid": string(vmi.GetUID()),
			}},
		},
		"spec": spec,
	}}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// TakeBack gives a move up; the VM stays where it is. One that is not there any more is not an error.
func (v *VMMover) TakeBack(ctx context.Context, moveID string) error {
	err := v.client.Resource(vmMigrations).Namespace(v.namespace).Delete(ctx, moveID, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Look reads what the cluster has of a move. The VM is read after the move, so of one that is done it says where it
// went.
func (v *VMMover) Look(ctx context.Context, move domain.VMMove) (domain.VMMoveLook, error) {
	var look domain.VMMoveLook
	migration, err := v.client.Resource(vmMigrations).Namespace(v.namespace).Get(ctx, move.ID, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return look, err
	}
	if err == nil {
		look.Asked = true
		switch statusField(migration, "phase") {
		case "Succeeded":
			look.Succeeded = true
		case "Failed":
			look.Failed = true
			look.Detail, _, _ = unstructured.NestedString(migration.Object, "status", "migrationState", "failureReason")
		default:
			if look.NoRoomSince, err = v.noRoomSince(ctx, string(migration.GetUID())); err != nil {
				return look, err
			}
		}
	}
	vmi, err := v.client.Resource(vmInstances).Namespace(v.namespace).Get(ctx, move.VMID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return look, nil
	}
	if err != nil {
		return look, err
	}
	look.Running = statusField(vmi, "phase") == "Running" && vmi.GetDeletionTimestamp() == nil
	look.Host = statusField(vmi, "nodeName")
	movable := conditionOf(vmi, "LiveMigratable")
	look.Movable = movable["status"] == "True"
	if !look.Movable {
		look.NotMovable, _ = movable["message"].(string)
	}
	vm, err := v.client.Resource(virtualMachines).Namespace(v.namespace).Get(ctx, move.VMID, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return look, err
	}
	look.DisksChanging = err == nil && disksChanging(vm, vmi)
	return look, nil
}

// disksChanging says whether an instance has not yet, or not any more, all the disks that its VM is to have while it runs.
func disksChanging(vm, vmi *unstructured.Unstructured) bool {
	volumes, _, _ := unstructured.NestedSlice(vmi.Object, "status", "volumeStatus")
	ready := map[string]bool{}
	for _, volume := range volumes {
		volume, _ := volume.(map[string]any)
		name, _ := volume["name"].(string)
		ready[name] = volume["phase"] == "Ready"
		if _, plugged := volume["hotplugVolume"]; plugged && !ready[name] {
			return true
		}
	}
	plugged := pluggedClaims(vmi, "spec", "volumes")
	for name := range plugged {
		if !ready[name] { // KubeVirt says nothing of a disk it has only just been given
			return true
		}
	}
	return !maps.Equal(pluggedClaims(vm, "spec", "template", "spec", "volumes"), plugged)
}

// pluggedClaims is what each disk that can come and go while the VM runs is made of. A CD's drive stays as its disc changes.
func pluggedClaims(o *unstructured.Unstructured, path ...string) map[string]string {
	claims := map[string]string{}
	volumes, _, _ := unstructured.NestedSlice(o.Object, path...)
	for _, volume := range volumes {
		volume, _ := volume.(map[string]any)
		name, _ := volume["name"].(string)
		for source, field := range map[string]string{"dataVolume": "name", "persistentVolumeClaim": "claimName"} {
			if plugged, _, _ := unstructured.NestedBool(volume, source, "hotpluggable"); plugged {
				claims[name], _, _ = unstructured.NestedString(volume, source, field)
			}
		}
	}
	return claims
}

// noRoomSince is when the cluster found no node for the pod of a migration, zero when it has or has not tried yet.
func (v *VMMover) noRoomSince(ctx context.Context, migrationUID string) (time.Time, error) {
	pods, err := v.client.Resource(corePods).Namespace(v.namespace).List(ctx, metav1.ListOptions{LabelSelector: migrationJobLabel + "=" + migrationUID})
	if err != nil {
		return time.Time{}, err
	}
	for i := range pods.Items {
		scheduled := conditionOf(&pods.Items[i], "PodScheduled")
		if scheduled["status"] != "False" || scheduled["reason"] != "Unschedulable" {
			continue
		}
		at, _ := scheduled["lastTransitionTime"].(string)
		return time.Parse(time.RFC3339, at)
	}
	return time.Time{}, nil
}

// conditionOf is an object's condition of a type, nil when it has none.
func conditionOf(object *unstructured.Unstructured, kind string) map[string]any {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, c := range conditions {
		if c, ok := c.(map[string]any); ok && c["type"] == kind {
			return c
		}
	}
	return nil
}
