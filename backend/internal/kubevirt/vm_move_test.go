package kubevirt

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func moverOf(objects ...runtime.Object) *VMMover {
	return NewVMMover("fjord-vms", dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{corePods: "PodList", vmMigrations: "VirtualMachineInstanceMigrationList"}, objects...))
}

func moveObject(apiVersion, kind, name string, labels, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": "fjord-vms", "uid": "uid-" + name, "labels": labels}, "status": status}}
}

func TestVMMoverAsksOnceAndTakesBack(t *testing.T) {
	ctx := context.Background()
	mover := moverOf(moveObject("kubevirt.io/v1", "VirtualMachineInstance", "platform-web", nil, nil), moveObject("kubevirt.io/v1", "VirtualMachineInstance", "platform-db", nil, nil))
	move := domain.VMMove{ID: "move-1", ProjectID: "platform", VMID: "platform-web", ChosenHost: "kvm2"}
	for range 2 {
		if err := mover.Ask(ctx, move); err != nil {
			t.Fatal(err)
		}
	}
	if err := mover.Ask(ctx, domain.VMMove{ID: "move-2", VMID: "platform-db"}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"move-1": "kvm2", "move-2": ""} {
		made, err := mover.client.Resource(vmMigrations).Namespace("fjord-vms").Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if host, found, _ := unstructured.NestedString(made.Object, "spec", "addedNodeSelector", "kubernetes.io/hostname"); host != want || found != (want != "") {
			t.Errorf("%s goes to %q, want %q", id, host, want)
		}
		if owners := made.GetOwnerReferences(); len(owners) != 1 || owners[0].Kind != "VirtualMachineInstance" || !strings.HasPrefix(string(owners[0].UID), "uid-platform-") {
			t.Errorf("%s goes with %+v", id, owners)
		}
	}
	for range 2 {
		if err := mover.TakeBack(ctx, "move-1"); err != nil {
			t.Fatal(err)
		}
	}
	if look, err := mover.Look(ctx, move); err != nil || look.Asked {
		t.Errorf("after taking it back: %+v %v", look, err)
	}
}

func TestVMMoverLooks(t *testing.T) {
	const vm, migration = "VirtualMachineInstance", "VirtualMachineInstanceMigration"
	condition := func(kind, status, reason, message string) []any {
		return []any{map[string]any{"type": kind, "status": status, "reason": reason, "message": message, "lastTransitionTime": "2026-12-28T01:00:00Z"}}
	}
	vmi := func(phase, node string, conditions []any) runtime.Object {
		return moveObject("kubevirt.io/v1", vm, "platform-web", nil, map[string]any{"phase": phase, "nodeName": node, "conditions": conditions})
	}
	movable := condition("LiveMigratable", "True", "", "")
	asked := func(status map[string]any) runtime.Object {
		return moveObject("kubevirt.io/v1", migration, "move-1", nil, status)
	}
	pod := func(of string) runtime.Object {
		return moveObject("v1", "Pod", "target", map[string]any{migrationJobLabel: "uid-" + of},
			map[string]any{"phase": "Pending", "conditions": condition("PodScheduled", "False", "Unschedulable", "no nodes")})
	}
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		want    domain.VMMoveLook
	}{
		{"not asked", []runtime.Object{vmi("Running", "kvm1", movable)}, domain.VMMoveLook{Running: true, Host: "kvm1", Movable: true}},
		{"cannot move", []runtime.Object{vmi("Running", "kvm1", condition("LiveMigratable", "False", "DisksNotLiveMigratable", "not shared"))},
			domain.VMMoveLook{Running: true, Host: "kvm1", NotMovable: "not shared"}},
		{"no vm", nil, domain.VMMoveLook{}},
		{"no room", []runtime.Object{vmi("Running", "kvm1", movable), asked(map[string]any{"phase": "Scheduling"}), pod("move-1")},
			domain.VMMoveLook{Asked: true, Running: true, Host: "kvm1", Movable: true, NoRoomSince: time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)}},
		{"no room for another", []runtime.Object{vmi("Running", "kvm1", movable), asked(map[string]any{"phase": "Scheduling"}), pod("move-2")},
			domain.VMMoveLook{Asked: true, Running: true, Host: "kvm1", Movable: true}},
		{"done", []runtime.Object{vmi("Running", "kvm2", movable), asked(map[string]any{"phase": "Succeeded"})},
			domain.VMMoveLook{Asked: true, Succeeded: true, Running: true, Host: "kvm2", Movable: true}},
		{"failed", []runtime.Object{vmi("Running", "kvm1", movable), asked(map[string]any{"phase": "Failed", "migrationState": map[string]any{"failureReason": "too slow"}})},
			domain.VMMoveLook{Asked: true, Failed: true, Detail: "too slow", Running: true, Host: "kvm1", Movable: true}},
	} {
		got, err := moverOf(tc.objects...).Look(context.Background(), domain.VMMove{ID: "move-1", VMID: "platform-web"})
		if err != nil || got != tc.want {
			t.Errorf("%s:\n got %+v %v\nwant %+v", tc.name, got, err, tc.want)
		}
	}
}

func TestVMMoverSeesDisksThatComeAndGo(t *testing.T) {
	object := func(kind, path, volumes, status string) *unstructured.Unstructured {
		return parsed(t, `{"apiVersion":"kubevirt.io/v1","kind":"`+kind+`","metadata":{"name":"platform-web","namespace":"fjord-vms"},"spec":`+
			fmt.Sprintf(path, `{"domain":{"devices":{"disks":[{"name":"root"},{"name":"cd","cdrom":{}}]}},"volumes":[{"name":"root","dataVolume":{"name":"root"}}`+volumes+`]}`)+`,"status":{"volumeStatus":[{"name":"root"}`+status+`]}}`)
	}
	const (
		data    = `,{"name":"data","dataVolume":{"name":"data-1","hotpluggable":true}}`
		disc    = `,{"name":"cd","persistentVolumeClaim":{"claimName":"iso-1","hotpluggable":true}}`
		another = `,{"name":"cd","persistentVolumeClaim":{"claimName":"iso-2","hotpluggable":true}}`
		ready   = `,{"name":"data","hotplugVolume":{},"phase":"Ready"}`
		inDrive = `,{"name":"cd","hotplugVolume":{},"phase":"Ready"}`
	)
	for name, c := range map[string]struct {
		vm, vmi, status string
		want            bool
	}{
		"only an empty drive":      {"", "", "", false},
		"there":                    {data + disc, disc + data, ready + inDrive, false},
		"no word of one yet":       {data + disc, disc + data, ready, true},
		"no phase yet":             {data, data, `,{"name":"data"}`, true},
		"asked for, not begun":     {data, "", "", true},
		"on its way":               {data, data, `,{"name":"data","hotplugVolume":{},"phase":"AttachedToNode"}`, true},
		"to go, not begun":         {"", data, ready, true},
		"on its way out":           {"", "", `,{"name":"data","hotplugVolume":{},"phase":"Detaching"}`, true},
		"another disc in the same": {another, disc, inDrive, true},
	} {
		look, err := moverOf(object("VirtualMachine", `{"template":{"spec":%s}}`, c.vm, ""), object("VirtualMachineInstance", "%s", c.vmi, c.status)).
			Look(context.Background(), domain.VMMove{ID: "move-1", VMID: "platform-web"})
		if err != nil || look.DisksChanging != c.want {
			t.Errorf("%s: %+v %v, want %v", name, look, err, c.want)
		}
	}
}
