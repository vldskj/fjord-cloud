package kubevirt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// tieAnnotation is on a VM that a move has tied to nodes. Its value is what the VM had before, as a hostTie.
const tieAnnotation = "fjord-cloud.io/tied-by-move"

// haltedAnnotation is on a VM that a move has turned off, from the same write on. Its value is the generation that write
// gave the VM: the cluster counts it up with each change of what is asked of the VM, so another one tells that somebody
// changed the VM since.
const haltedAnnotation = "fjord-cloud.io/halted-by-move"

const hostnameLabel = "kubernetes.io/hostname"

// hostTie is where a VM may run, as its template has it.
type hostTie struct {
	NodeSelector map[string]any `json:"nodeSelector,omitempty"`
	Affinity     map[string]any `json:"affinity,omitempty"`
}

// onTemplate is the path of a field of the VM that its instances are made with.
func onTemplate(field string) []string { return []string{"spec", "template", "spec", field} }

func (t hostTie) write(vm map[string]any) error {
	for field, value := range map[string]map[string]any{"nodeSelector": t.NodeSelector, "affinity": t.Affinity} {
		path := onTemplate(field)
		if value == nil {
			unstructured.RemoveNestedField(vm, path...)
		} else if err := unstructured.SetNestedMap(vm, value, path...); err != nil {
			return err
		}
	}
	return nil
}

// tieVM has a VM start on a move's chosen node, or on any but the one it was on.
func tieVM(vm map[string]any, move domain.VMMove) error {
	if err := untieVM(vm); err != nil {
		return err
	}
	var tie hostTie
	tie.NodeSelector, _, _ = unstructured.NestedMap(vm, onTemplate("nodeSelector")...)
	tie.Affinity, _, _ = unstructured.NestedMap(vm, onTemplate("affinity")...)
	before, err := json.Marshal(tie)
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedField(vm, string(before), "metadata", "annotations", tieAnnotation); err != nil {
		return err
	}
	if move.ChosenHost != "" {
		if tie.NodeSelector == nil {
			tie.NodeSelector = map[string]any{}
		}
		tie.NodeSelector[hostnameLabel] = move.ChosenHost
		return tie.write(vm)
	}
	if tie.Affinity == nil {
		tie.Affinity = map[string]any{}
	}
	required := []string{"nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"}
	// A node has to meet one of the terms, so each gets it.
	terms, _, _ := unstructured.NestedSlice(tie.Affinity, required...)
	if len(terms) == 0 {
		terms = []any{map[string]any{}}
	}
	for _, term := range terms {
		term, ok := term.(map[string]any)
		if !ok {
			return errors.New("the virtual machine's node affinity cannot be read")
		}
		expressions, _ := term["matchExpressions"].([]any)
		term["matchExpressions"] = append(expressions, map[string]any{"key": hostnameLabel, "operator": "NotIn", "values": []any{move.FromHost}})
	}
	if err := unstructured.SetNestedSlice(tie.Affinity, terms, required...); err != nil {
		return err
	}
	return tie.write(vm)
}

// untieVM puts back where a VM may run. It changes nothing on one that no move has tied.
func untieVM(vm map[string]any) error {
	before, tied, _ := unstructured.NestedString(vm, "metadata", "annotations", tieAnnotation)
	if !tied {
		return nil
	}
	var tie hostTie
	if err := json.Unmarshal([]byte(before), &tie); err != nil {
		return fmt.Errorf("read %s: %w", tieAnnotation, err)
	}
	unstructured.RemoveNestedField(vm, "metadata", "annotations", tieAnnotation)
	return tie.write(vm)
}

// Restart does one act of a move by a restart: domain.VMMoveHalt and the others. Each is one write to the VM.
func (v *VMMover) Restart(ctx context.Context, move domain.VMMove, act string) error {
	vms := v.client.Resource(virtualMachines).Namespace(v.namespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vm, err := vms.Get(ctx, move.VMID, metav1.GetOptions{})
		if err != nil {
			return err
		}
		change, strategy := untieVM, ""
		before, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy")
		switch act {
		case domain.VMMoveHalt:
			strategy = "Halted"
		case domain.VMMoveStartThere:
			strategy = "Always"
			change = func(vm map[string]any) error { return tieVM(vm, move) }
		case domain.VMMoveStartAnywhere:
			strategy = "Always"
		case domain.VMMoveFree:
		default:
			return fmt.Errorf("a move has no act %q", act)
		}
		if err := change(vm.Object); err != nil {
			return err
		}
		unstructured.RemoveNestedField(vm.Object, "metadata", "annotations", haltedAnnotation)
		if strategy == "Halted" && before != "Halted" {
			after := strconv.FormatInt(vm.GetGeneration()+1, 10)
			if err := unstructured.SetNestedField(vm.Object, after, "metadata", "annotations", haltedAnnotation); err != nil {
				return err
			}
		}
		if strategy != "" {
			if err := unstructured.SetNestedField(vm.Object, strategy, "spec", "runStrategy"); err != nil {
				return err
			}
		}
		_, err = vms.Update(ctx, vm, metav1.UpdateOptions{})
		return err
	})
}

// FailedDisk names a disk that the VM is to have and that could not be made. KubeVirt lets a VM run on without a disk that
// was to be attached to it then, but starts none with a failed DataVolume
// (kubevirt v1.9.1 pkg/virt-controller/watch/vmi/lifecycle.go updateStatus).
func (v *VMMover) FailedDisk(ctx context.Context, vmID string) (string, error) {
	vm, err := v.client.Resource(virtualMachines).Namespace(v.namespace).Get(ctx, vmID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	for _, volume := range volumes {
		volume, _ := volume.(map[string]any)
		name, _, _ := unstructured.NestedString(volume, "dataVolume", "name")
		if name == "" { // a claim has the name of the DataVolume it was made by
			name, _, _ = unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
		}
		if name == "" {
			continue
		}
		dv, err := v.client.Resource(dataVolumes).Namespace(v.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
		if err == nil && statusField(dv, "phase") == "Failed" {
			return name, nil
		}
	}
	return "", nil
}

// LookAtRestart reads what the cluster has of a VM that is moved by a restart.
func (v *VMMover) LookAtRestart(ctx context.Context, vmID string) (domain.VMRestartLook, error) {
	var look domain.VMRestartLook
	vm, err := v.client.Resource(virtualMachines).Namespace(v.namespace).Get(ctx, vmID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return look, nil
	}
	if err != nil {
		return look, err
	}
	look.Exists = true
	strategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy")
	look.Halted = strategy == "Halted"
	_, look.Tied = vm.GetAnnotations()[tieAnnotation]
	if look.Halted {
		var generation string
		generation, look.ByMove = vm.GetAnnotations()[haltedAnnotation]
		look.Since = generation == strconv.FormatInt(vm.GetGeneration(), 10)
	}
	vmi, err := v.client.Resource(vmInstances).Namespace(v.namespace).Get(ctx, vmID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return look, nil
	}
	if err != nil {
		return look, err
	}
	look.Instance = true
	look.Running = !look.Halted && statusField(vmi, "phase") == "Running" && vmi.GetDeletionTimestamp() == nil
	look.Host = statusField(vmi, "nodeName")
	return look, nil
}
