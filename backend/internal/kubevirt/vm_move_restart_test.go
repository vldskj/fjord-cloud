package kubevirt

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func vmToMove(t *testing.T, template string) *unstructured.Unstructured {
	t.Helper()
	return parsed(t, `{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachine","metadata":{"name":"platform-web","namespace":"fjord-vms","annotations":{"kept":"yes"}},
"spec":{"runStrategy":"Always","template":{"spec":`+template+`}}}`)
}

func TestVMMoverRestarts(t *testing.T) {
	const apart = `{"key":"kubernetes.io/hostname","operator":"NotIn","values":["kvm1"]}`
	const required = `{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":`
	for name, c := range map[string]struct{ chosen, before, tied string }{
		"any":              {"", `{"domain":{}}`, `{"domain":{},"affinity":` + required + `[{"matchExpressions":[` + apart + `]}]}}}}`},
		"chosen":           {"kvm2", `{"domain":{}}`, `{"domain":{},"nodeSelector":{"kubernetes.io/hostname":"kvm2"}}`},
		"chosen, and more": {"kvm2", `{"nodeSelector":{"ssd":"yes"}}`, `{"nodeSelector":{"ssd":"yes","kubernetes.io/hostname":"kvm2"}}`},
		"any, of a few":    {"", `{"affinity":` + required + `[{"matchExpressions":[{"key":"ssd","operator":"Exists"}]},{}]}}}}`, `{"affinity":` + required + `[{"matchExpressions":[{"key":"ssd","operator":"Exists"},` + apart + `]},{"matchExpressions":[` + apart + `]}]}}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mover := moverOf(vmToMove(t, c.before))
			move := domain.VMMove{ID: "move-1", VMID: "platform-web", FromHost: "kvm1", ChosenHost: c.chosen}
			for _, step := range []struct {
				act, strategy, template string
				tied                    bool
			}{
				{domain.VMMoveHalt, "Halted", c.before, false},
				{domain.VMMoveStartThere, "Always", c.tied, true},
				{domain.VMMoveStartThere, "Always", c.tied, true}, // again, as after an API that ended in between
				{domain.VMMoveHalt, "Halted", c.before, false},
				{domain.VMMoveStartAnywhere, "Always", c.before, false},
				{domain.VMMoveStartThere, "Always", c.tied, true},
				{domain.VMMoveFree, "Always", c.before, false},
				{domain.VMMoveFree, "Always", c.before, false},
			} {
				if err := mover.Restart(ctx, move, step.act); err != nil {
					t.Fatalf("%s: %v", step.act, err)
				}
				vm, err := mover.client.Resource(virtualMachines).Namespace("fjord-vms").Get(ctx, "platform-web", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				var want map[string]any
				if err := json.Unmarshal([]byte(step.template), &want); err != nil {
					t.Fatal(err)
				}
				strategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy")
				got, _, _ := unstructured.NestedMap(vm.Object, "spec", "template", "spec")
				if strategy != step.strategy || !reflect.DeepEqual(got, want) || vm.GetAnnotations()["kept"] != "yes" {
					t.Errorf("%s: %s %v, want %s %v", step.act, strategy, got, step.strategy, want)
				}
				if look, err := mover.LookAtRestart(ctx, "platform-web"); err != nil || look.Tied != step.tied || look.Halted != (step.strategy == "Halted") {
					t.Errorf("%s: %+v %v", step.act, look, err)
				}
			}
			if err := mover.Restart(ctx, move, "jump"); err == nil {
				t.Error("an act that there is not")
			}
		})
	}
}

func TestVMMoverLooksAtRestart(t *testing.T) {
	ctx := context.Background()
	vmi := func(phase string, going bool) *unstructured.Unstructured {
		o := moveObject("kubevirt.io/v1", "VirtualMachineInstance", "platform-web", nil, map[string]any{"phase": phase, "nodeName": "kvm2"})
		if going {
			now := metav1.Now()
			o.SetDeletionTimestamp(&now)
		}
		return o
	}
	halted := vmToMove(t, `{}`)
	if err := unstructured.SetNestedField(halted.Object, "Halted", "spec", "runStrategy"); err != nil {
		t.Fatal(err)
	}
	on := vmToMove(t, `{}`)
	for name, c := range map[string]struct {
		mover *VMMover
		want  domain.VMRestartLook
	}{
		"gone":     {moverOf(), domain.VMRestartLook{}},
		"off":      {moverOf(halted), domain.VMRestartLook{Exists: true, Halted: true}},
		"goes off": {moverOf(halted, vmi("Running", false)), domain.VMRestartLook{Exists: true, Halted: true, Instance: true, Host: "kvm2"}},
		"ends":     {moverOf(on, vmi("Running", true)), domain.VMRestartLook{Exists: true, Instance: true, Host: "kvm2"}},
		"starts":   {moverOf(on, vmi("Scheduled", false)), domain.VMRestartLook{Exists: true, Instance: true, Host: "kvm2"}},
		"runs":     {moverOf(on, vmi("Running", false)), domain.VMRestartLook{Exists: true, Instance: true, Running: true, Host: "kvm2"}},
	} {
		if got, err := c.mover.LookAtRestart(ctx, "platform-web"); err != nil || got != c.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

// The generation that the cluster gives a VM tells whether the VM was changed since a move turned it off.
func TestVMMoverKnowsItsOwnHalt(t *testing.T) {
	ctx := context.Background()
	vm := vmToMove(t, `{"domain":{}}`)
	vm.SetGeneration(4)
	mover := moverOf(vm)
	vms := mover.client.Resource(virtualMachines).Namespace("fjord-vms")
	move := domain.VMMove{ID: "move-1", VMID: "platform-web", FromHost: "kvm1"}
	do := func(act string) {
		t.Helper()
		if err := mover.Restart(ctx, move, act); err != nil {
			t.Fatal(err)
		}
	}
	// The fake cluster does not count.
	counted := func(generation int64, strategy string) {
		t.Helper()
		vm, err := vms.Get(ctx, "platform-web", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		vm.SetGeneration(generation)
		if err := unstructured.SetNestedField(vm.Object, strategy, "spec", "runStrategy"); err != nil {
			t.Fatal(err)
		}
		if _, err := vms.Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, byMove, since bool) {
		t.Helper()
		if look, err := mover.LookAtRestart(ctx, "platform-web"); err != nil || look.ByMove != byMove || look.Since != since {
			t.Errorf("%s: %+v %v", when, look, err)
		}
	}
	do(domain.VMMoveHalt)
	counted(5, "Halted")
	want("turned off", true, true)
	do(domain.VMMoveHalt) // again: it was off already, and by whom is not known from here
	want("again", false, false)

	counted(6, "Always")
	do(domain.VMMoveHalt)
	counted(9, "Halted")
	want("turned on and off since", true, false)
	do(domain.VMMoveStartThere)
	counted(10, "Halted")
	want("turned off by its user after the start", false, false)
}

// A VM that a move left tied, as when the API was set back meanwhile, starts wherever there is room.
func TestStartUntiesAVM(t *testing.T) {
	vm := vmToMove(t, `{"domain":{}}`)
	if err := tieVM(vm.Object, domain.VMMove{ChosenHost: "kvm2"}); err != nil {
		t.Fatal(err)
	}
	vm.SetAnnotations(map[string]string{"kept": "yes", tieAnnotation: vm.GetAnnotations()[tieAnnotation], haltedAnnotation: "7"})
	applier := &recordingApplier{vm: vm.Object}
	if err := NewProvisioner("fjord-vms", "fast", applier).StartVirtualMachine(context.Background(), domain.VirtualMachine{ID: "platform-web"}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedMap(vm.Object, "spec", "template", "spec", "nodeSelector"); found || len(vm.GetAnnotations()) != 1 {
		t.Errorf("still tied: %v", vm.Object)
	}
	if len(applier.runStrategies) != 1 || applier.runStrategies[0] != "Always" {
		t.Errorf("run strategies %v", applier.runStrategies)
	}
}

func TestVMMoverFindsTheDiskThatFailed(t *testing.T) {
	vm := parsed(t, `{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachine","metadata":{"name":"platform-web","namespace":"fjord-vms"},"spec":{"template":{"spec":{"volumes":[
		{"name":"root","dataVolume":{"name":"root"}},{"name":"init","cloudInitNoCloud":{}},{"name":"gone","dataVolume":{"name":"gone"}},
		{"name":"data","persistentVolumeClaim":{"claimName":"data-1","hotpluggable":true}}]}}}}`)
	for phase, want := range map[string]string{"Succeeded": "", "ImportInProgress": "", "Failed": "data-1"} {
		got, err := moverOf(vm, moveObject("cdi.kubevirt.io/v1beta1", "DataVolume", "root", nil, map[string]any{"phase": "Succeeded"}),
			moveObject("cdi.kubevirt.io/v1beta1", "DataVolume", "of-another", nil, map[string]any{"phase": "Failed"}),
			moveObject("cdi.kubevirt.io/v1beta1", "DataVolume", "data-1", nil, map[string]any{"phase": phase})).FailedDisk(context.Background(), "platform-web")
		if err != nil || got != want {
			t.Errorf("%s: %q %v", phase, got, err)
		}
	}
	if got, err := moverOf().FailedDisk(context.Background(), "platform-web"); err != nil || got != "" {
		t.Errorf("no VM: %q %v", got, err)
	}
}
