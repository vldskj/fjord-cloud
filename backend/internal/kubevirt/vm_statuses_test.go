package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func statusesClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}:         "VirtualMachineList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
		{Version: "v1", Resource: "persistentvolumeclaims"}:                        "PersistentVolumeClaimList",
		{Version: "v1", Resource: "events"}:                                        "EventList",
	}, objects...)
	// The fake client does not look at field selectors.
	client.PrependReactor("list", "events", func(action clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "EventList"}}
		for _, object := range objects {
			event, ok := object.(*unstructured.Unstructured)
			if !ok || event.GetKind() != "Event" {
				continue
			}
			name, _, _ := unstructured.NestedString(event.Object, "involvedObject", "name")
			if action.(clienttesting.ListAction).GetListRestrictions().Fields.Matches(fields.Set{"type": stringField(event, "type"), "involvedObject.name": name}) {
				list.Items = append(list.Items, *event)
			}
		}
		return true, list, nil
	})
	return client
}

func inCluster(apiVersion, kind, name, project string, status map[string]any) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": "fjord-vms"}}}
	object.SetUID(types.UID(kind + "-" + name))
	if project != "" {
		object.SetLabels(map[string]string{"fjord-cloud.io/project": project})
	}
	if status != nil {
		object.Object["status"] = status
	}
	return object
}

// Every mix of what a VM, its instance and its disk can say, and every way an import can go wrong, has to be the
// same status read one VM at a time and read from the listings.
func TestStatusesAreThoseOfOneVMAtATime(t *testing.T) {
	var objects []runtime.Object
	var vms []domain.VirtualMachine
	add := func(id, label, vmStatus, phase, disk string) domain.VirtualMachine {
		vm := domain.VirtualMachine{ID: id, ProjectID: "web", Status: "Stored"}
		if vmStatus != "-" {
			objects = append(objects, inCluster("kubevirt.io/v1", "VirtualMachine", id, label, map[string]any{"printableStatus": vmStatus}))
		}
		if phase != "-" {
			objects = append(objects, inCluster("kubevirt.io/v1", "VirtualMachineInstance", id, label, map[string]any{"phase": phase}))
		}
		if disk != "-" {
			objects = append(objects, inCluster("cdi.kubevirt.io/v1beta1", "DataVolume", RootDiskName(id, 0), "", map[string]any{"phase": disk}))
		}
		vms = append(vms, vm)
		return vm
	}
	for a, vmStatus := range []string{"-", "", "Provisioning", "Starting", "Running", "Stopping", "Stopped", "Terminating", "ErrorUnschedulable", "ErrorPvcNotFound", "DataVolumeError", "CrashLoopBackOff", "ErrImagePull", "Unknown"} {
		for b, phase := range []string{"-", "", "Pending", "Scheduling", "Running", "Succeeded", "Failed"} {
			for c, disk := range []string{"-", "", "Pending", "ImportInProgress", "Succeeded", "Failed"} {
				add(fmt.Sprintf("web-%d-%d-%d", a, b, c), "web", vmStatus, phase, disk)
			}
		}
	}
	event := func(about, uid, kind, reason string, count int64) {
		e := inCluster("v1", "Event", fmt.Sprintf("e%d", len(objects)), "", nil)
		e.Object["type"], e.Object["reason"], e.Object["message"], e.Object["count"] = "Warning", reason, "it said no", count
		e.Object["involvedObject"] = map[string]any{"kind": kind, "name": about, "uid": uid}
		objects = append(objects, e)
	}
	importing := func(id string) string {
		add(id, "web", "Provisioning", "-", "ImportInProgress")
		objects = append(objects, inCluster("v1", "PersistentVolumeClaim", RootDiskName(id, 0), "", nil))
		return RootDiskName(id, 0)
	}
	disk := importing("web-disk-error")
	event(disk, "DataVolume-"+disk, "DataVolume", "Error", 1)
	disk = importing("web-earlier-disk-error")
	event(disk, "of-an-earlier-one", "DataVolume", "Error", 1)
	disk = importing("web-import-failed")
	event("prime-PersistentVolumeClaim-"+disk, "x", "PersistentVolumeClaim", "ErrImportFailed", 3)
	disk = importing("web-import-failed-once")
	event("prime-PersistentVolumeClaim-"+disk, "x", "PersistentVolumeClaim", "ErrImportFailed", 1)
	add("web-old", "", "Running", "Running", "Succeeded") // without the label
	reverted := add("web-reverted", "web", "Running", "Running", "Failed")
	objects = append(objects, inCluster("cdi.kubevirt.io/v1beta1", "DataVolume", RootDiskName(reverted.ID, 2), "", map[string]any{"phase": "Succeeded"}))
	vms[len(vms)-1].RootDiskGeneration = 2

	reader := NewStatusReader("fjord-vms", "", statusesClient(objects...))
	got, err := reader.VirtualMachineStatuses(context.Background(), "web", vms)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, vm := range vms {
		want, err := reader.GetVirtualMachineStatus(context.Background(), vm)
		if err != nil {
			t.Fatal(err)
		}
		if got[vm.ID] != want {
			t.Errorf("%s: %q from the listings, %q alone", vm.ID, got[vm.ID], want)
		}
		seen[want]++
	}
	for _, status := range []string{"Missing", "Importing", "Failed", "Running", "Stopped", "Provisioning"} {
		if seen[status] == 0 {
			t.Errorf("no VM was %s", status)
		}
	}
	for id, want := range map[string]string{"web-disk-error": "Failed", "web-earlier-disk-error": "Importing", "web-import-failed": "Failed", "web-import-failed-once": "Importing", "web-old": "Running", "web-reverted": "Running"} {
		if got[id] != want {
			t.Errorf("%s: %q, want %q", id, got[id], want)
		}
	}
}

// Two projects read at the same time get their own VMs, and a few listings do for many VMs and many readers.
func TestStatusesAreSharedButNotBetweenProjects(t *testing.T) {
	var objects []runtime.Object
	vms := map[string][]domain.VirtualMachine{}
	for project, status := range map[string]string{"web": "Running", "data": "Stopped"} {
		for i := range 60 {
			id := fmt.Sprintf("%s-%d", project, i)
			vms[project] = append(vms[project], domain.VirtualMachine{ID: id, ProjectID: project})
			objects = append(objects, inCluster("kubevirt.io/v1", "VirtualMachine", id, project, map[string]any{"printableStatus": status}),
				inCluster("cdi.kubevirt.io/v1beta1", "DataVolume", RootDiskName(id, 0), "", map[string]any{"phase": "Succeeded"}))
		}
	}
	client := statusesClient(objects...)
	reader := NewStatusReader("fjord-vms", "", client)
	var wait sync.WaitGroup
	for range 10 {
		for project, want := range map[string]string{"web": "Running", "data": "Stopped"} {
			wait.Add(1)
			go func() {
				defer wait.Done()
				got, err := reader.VirtualMachineStatuses(context.Background(), project, vms[project])
				if err != nil || len(got) != 60 {
					t.Errorf("%s: %d statuses, %v", project, len(got), err)
				}
				for _, vm := range vms[project] {
					if got[vm.ID] != want {
						t.Errorf("%s is %q, want %q", vm.ID, got[vm.ID], want)
					}
				}
			}()
		}
	}
	wait.Wait()
	if n := len(client.Actions()); n > 5 { // VMs and instances of each project, and the disks
		t.Errorf("%d requests: %v", n, client.Actions())
	}
	// Asked for another project's VM, it does not take it from what it read for that project.
	got, err := reader.VirtualMachineStatuses(context.Background(), "web", []domain.VirtualMachine{{ID: "web-0", ProjectID: "web"}})
	if err != nil || len(got) != 1 || got["web-0"] != "Running" {
		t.Errorf("%v %v", got, err)
	}
}

func TestAListingIsNotKept(t *testing.T) {
	client := statusesClient(inCluster("kubevirt.io/v1", "VirtualMachine", "web-a", "web", map[string]any{"printableStatus": "Running"}))
	reader := NewStatusReader("fjord-vms", "", client)
	vms := []domain.VirtualMachine{{ID: "web-a", ProjectID: "web"}}
	read := func(want string) {
		t.Helper()
		if got, err := reader.VirtualMachineStatuses(context.Background(), "web", vms); err != nil || got["web-a"] != want {
			t.Errorf("%v %v, want %s", got, err, want)
		}
	}
	read("Running")
	stopped := inCluster("kubevirt.io/v1", "VirtualMachine", "web-a", "web", map[string]any{"printableStatus": "Stopped"})
	if err := client.Tracker().Update(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, stopped, "fjord-vms"); err != nil {
		t.Fatal(err)
	}
	if got, _ := reader.GetVirtualMachineStatus(context.Background(), vms[0]); got != "Stopped" {
		t.Errorf("read alone, for deciding, it is %q", got)
	}
	time.Sleep(sharedListAge + 200*time.Millisecond)
	read("Stopped")
	kept := func() int {
		reader.shared.mu.Lock()
		defer reader.shared.mu.Unlock()
		return len(reader.shared.lists)
	}
	for deadline := time.Now().Add(20 * time.Second); kept() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d listings are kept", kept())
		}
	}
}

// Who gives up gets an answer at once, and does not take the listing from the others.
func TestGivingUpOnAListing(t *testing.T) {
	client := statusesClient(inCluster("kubevirt.io/v1", "VirtualMachine", "web-a", "web", map[string]any{"printableStatus": "Running"}))
	started, release := make(chan struct{}), make(chan struct{})
	client.PrependReactor("list", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) {
		close(started)
		<-release
		return false, nil, nil
	})
	reader := NewStatusReader("fjord-vms", "", client)
	vms := []domain.VirtualMachine{{ID: "web-a", ProjectID: "web"}}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := reader.VirtualMachineStatuses(ctx, "web", vms)
		first <- err
	}()
	<-started
	second := make(chan string, 1)
	go func() {
		got, _ := reader.VirtualMachineStatuses(context.Background(), "web", vms)
		second <- got["web-a"]
	}()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the first got %v", err)
	}
	close(release)
	if got := <-second; got != "Running" {
		t.Errorf("the second got %q", got)
	}
}

// Many VMs that are not in the cluster cost no request each, and one that is still being made is not called missing.
func TestVMsThatAreNotThere(t *testing.T) {
	client := statusesClient(inCluster("cdi.kubevirt.io/v1beta1", "DataVolume", RootDiskName("disk-only", 0), "", map[string]any{"phase": "ImportInProgress"}))
	reader := NewStatusReader("fjord-vms", "", client)
	now := time.Now()
	vms := []domain.VirtualMachine{
		{ID: "new", Status: "Provisioning", CreatedAt: now},
		{ID: "slow", Status: "Provisioning", CreatedAt: now.Add(-vmListedAfter - time.Second)},
		{ID: "disk-only", Status: "Provisioning", CreatedAt: now.Add(-vmListedAfter - time.Second)},
	}
	for i := range 60 {
		vms = append(vms, domain.VirtualMachine{ID: fmt.Sprintf("gone-%d", i), Status: "Provisioning", CreatedAt: now.Add(-time.Hour)})
	}
	got, err := reader.VirtualMachineStatuses(context.Background(), "web", vms)
	if err != nil || len(got) != len(vms) {
		t.Fatalf("%d of %d, %v", len(got), len(vms), err)
	}
	for _, vm := range vms {
		want := map[string]string{"new": "Provisioning", "slow": "Provisioning", "disk-only": "Importing"}[vm.ID]
		if want == "" {
			want = "Missing"
		}
		if got[vm.ID] != want {
			t.Errorf("%s: %q, want %q", vm.ID, got[vm.ID], want)
		}
	}
	if n := len(client.Actions()); n > 11 { // seven listings, and the new one alone
		t.Errorf("%d requests", n)
	}
	// Not being able to list is not the same as not being there.
	for _, resource := range []string{"virtualmachines", "virtualmachineinstances", "datavolumes"} {
		client := statusesClient()
		client.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
		if got, err := NewStatusReader("fjord-vms", "", client).VirtualMachineStatuses(context.Background(), "web", vms); err == nil || len(got) != 0 {
			t.Errorf("without a listing of %s: %v %v", resource, got, err)
		}
	}
	// The same for the listing that does without the label.
	client = statusesClient()
	client.PrependReactor("list", "virtualmachines", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return action.(clienttesting.ListAction).GetListRestrictions().Labels.Empty(), nil, errors.New("no")
	})
	if got, err := NewStatusReader("fjord-vms", "", client).VirtualMachineStatuses(context.Background(), "web", vms); err == nil || len(got) != 0 {
		t.Errorf("without the second listing: %v %v", got, err)
	}
}
