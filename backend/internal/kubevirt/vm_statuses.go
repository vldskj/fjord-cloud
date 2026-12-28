package kubevirt

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// How long one listing serves everybody who asks, counted from its start, and how long it may take.
const (
	sharedListAge     = time.Second
	sharedListTimeout = 10 * time.Second
)

// A VM is recorded before it is made in the cluster. For vmListedAfter a listing can still lack one that is there, and
// for vmMadeWithin one that is not there is still being made.
const (
	vmListedAfter = 10 * time.Second
	vmMadeWithin  = time.Minute
)

// sharedLists lets requests of the same moment share one listing. What it gives is up to sharedListAge old, so it is
// for showing, never for deciding whether something may be changed, and nobody may write to the objects.
type sharedLists struct {
	mu    sync.Mutex
	lists map[sharedListKey]*sharedList
}

type sharedListKey struct {
	resource schema.GroupVersionResource
	labels   string
	fields   string
}

type sharedList struct {
	done   chan struct{}
	items  []unstructured.Unstructured
	byName map[string]*unstructured.Unstructured
	err    error
}

// list returns the namespace's objects of key. A reader who gives up does not end the listing for the others.
func (r *StatusReader) list(ctx context.Context, key sharedListKey) (*sharedList, error) {
	r.shared.mu.Lock()
	l := r.shared.lists[key]
	if l == nil {
		l = &sharedList{done: make(chan struct{})}
		if r.shared.lists == nil {
			r.shared.lists = map[sharedListKey]*sharedList{}
		}
		r.shared.lists[key] = l
		time.AfterFunc(sharedListAge, func() {
			r.shared.mu.Lock()
			defer r.shared.mu.Unlock()
			delete(r.shared.lists, key)
		})
		go func() {
			defer close(l.done)
			defer crash.Into(&l.err, "list "+key.resource.Resource) // before the others are told that it is done
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedListTimeout)
			defer cancel()
			found, err := r.client.Resource(key.resource).Namespace(r.namespace).List(ctx, v1.ListOptions{LabelSelector: key.labels, FieldSelector: key.fields})
			if err != nil {
				l.err = err
				return
			}
			l.items = found.Items
			l.byName = make(map[string]*unstructured.Unstructured, len(found.Items))
			for i := range found.Items {
				l.byName[found.Items[i].GetName()] = &found.Items[i]
			}
		}()
	}
	r.shared.mu.Unlock()
	select {
	case <-l.done:
		return l, l.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// VirtualMachineStatuses tells what GetVirtualMachineStatus does for each of a project's VMs, by VM ID, from a few
// listings however many VMs there are. They can be a second old, so a change must not be decided on them. One that is
// still being made keeps the status it has. A VM whose status could not be read is left out, with the error.
func (r *StatusReader) VirtualMachineStatuses(ctx context.Context, projectID string, vms []domain.VirtualMachine) (map[string]string, error) {
	statuses := make(map[string]string, len(vms))
	if r == nil || r.client == nil {
		for _, vm := range vms {
			statuses[vm.ID] = vm.Status
		}
		return statuses, nil
	}
	if len(vms) == 0 {
		return statuses, nil
	}
	project := "fjord-cloud.io/project=" + projectID
	var machines, instances, disks *sharedList
	var errs [3]error
	together(
		func() { machines, errs[0] = r.list(ctx, sharedListKey{resource: virtualMachines, labels: project}) },
		func() { instances, errs[1] = r.list(ctx, sharedListKey{resource: vmInstances, labels: project}) },
		// Root disks that KubeVirt makes from a VM's template do not say which project they are of.
		func() { disks, errs[2] = r.list(ctx, sharedListKey{resource: dataVolumes}) },
	)
	err := errors.Join(errs[:]...)
	if err != nil {
		return statuses, err
	}
	allMachines, allInstances := machines, instances
	if slices.ContainsFunc(vms, func(vm domain.VirtualMachine) bool { return machines.byName[vm.ID] == nil }) {
		// Not all have the label.
		if allMachines, err = r.list(ctx, sharedListKey{resource: schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}}); err != nil {
			return statuses, err
		}
		if allInstances, err = r.list(ctx, sharedListKey{resource: vmInstances}); err != nil {
			return statuses, err
		}
	}
	var importing []domain.VirtualMachine
	var failed error
	for _, vm := range vms {
		machine, instance := machines.byName[vm.ID], instances.byName[vm.ID]
		if machine == nil {
			machine, instance = allMachines.byName[vm.ID], allInstances.byName[vm.ID]
		}
		age := time.Since(vm.CreatedAt)
		if machine == nil && age < vmListedAfter {
			status, err := r.GetVirtualMachineStatus(ctx, vm)
			if err != nil {
				failed = err
				continue
			}
			if status == "Missing" {
				status = vm.Status
			}
			statuses[vm.ID] = status
			continue
		}
		status := runtimeStatus(machine, instance, disks.byName[RootDiskName(vm.ID, vm.RootDiskGeneration)])
		if status == "Missing" && age < vmMadeWithin {
			status = vm.Status
		}
		if status == "Importing" {
			importing = append(importing, vm)
			continue
		}
		statuses[vm.ID] = status
	}
	if len(importing) == 0 {
		return statuses, failed
	}
	claims, err := r.list(ctx, sharedListKey{resource: schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}})
	if err != nil {
		return statuses, err
	}
	warnings, err := r.list(ctx, sharedListKey{resource: schema.GroupVersionResource{Version: "v1", Resource: "events"}, fields: "type=Warning"})
	if err != nil {
		return statuses, err
	}
	eventsOf := map[string][]*unstructured.Unstructured{} // by the name of what they are about
	for i := range warnings.items {
		name, _, _ := unstructured.NestedString(warnings.items[i].Object, "involvedObject", "name")
		eventsOf[name] = append(eventsOf[name], &warnings.items[i])
	}
	for _, vm := range importing {
		disk := RootDiskName(vm.ID, vm.RootDiskGeneration)
		statuses[vm.ID] = "Importing"
		if importFailure(importEventsOf(eventsOf, disk, disks.byName[disk], claims.byName[disk])) != "" || dataVolumeFailed(disks.byName[disk]) {
			statuses[vm.ID] = "Failed"
		}
	}
	return statuses, failed
}

// importEventsOf picks from events, by the name of what they are about, those listImportEvents would return.
func importEventsOf(events map[string][]*unstructured.Unstructured, disk string, dv, pvc *unstructured.Unstructured) []*unstructured.Unstructured {
	var picked []*unstructured.Unstructured
	for _, event := range events[disk] {
		uid, _, _ := unstructured.NestedString(event.Object, "involvedObject", "uid")
		if dv != nil && uid == string(dv.GetUID()) { // not of an earlier DataVolume of the same name
			picked = append(picked, event)
		}
	}
	if pvc != nil && pvc.GetUID() != "" {
		picked = append(picked, events["prime-"+string(pvc.GetUID())]...)
	}
	return picked
}
