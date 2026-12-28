package kubevirt

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func launcherPod(name, vmID string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "fjord-vms", CreationTimestamp: metav1.NewTime(created),
			Labels: map[string]string{"vm.kubevirt.io/name": vmID, "kubevirt.io": "virt-launcher"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "guest-console-log", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
}

// instanceOn is a cluster in which platform-web runs on a node; with none it has no VM instance.
func instanceOn(node string) *dynamicfake.FakeDynamicClient {
	var objects []runtime.Object
	if node != "" {
		objects = append(objects, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
			"metadata": map[string]any{"name": "platform-web", "namespace": "fjord-vms"},
			"status":   map[string]any{"nodeName": node},
		}})
	}
	return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
}

func TestBootLogOfAMovingVMIsTheOneWhereItRuns(t *testing.T) {
	now := time.Now()
	on := func(node, name string, age time.Duration) *corev1.Pod {
		pod := launcherPod(name, "platform-web", now.Add(-age))
		pod.Spec.NodeName = node
		return pod
	}
	source, target := on("kvm1", "source", time.Hour), on("kvm2", "target", 0)
	ended := on("kvm1", "source", time.Hour)
	ended.Status.Phase = corev1.PodSucceeded
	for _, tc := range []struct {
		name, node, want string
		pods             []runtime.Object
	}{
		{"moving", "kvm1", "source", []runtime.Object{target, source}},
		{"arrived, the old pod not ended", "kvm2", "target", []runtime.Object{source, target}},
		{"arrived", "kvm2", "target", []runtime.Object{ended, target}},
		{"restarted on the same node", "kvm1", "new", []runtime.Object{on("kvm1", "new", 0), source}},
		{"no node known", "", "target", []runtime.Object{source, target}},
		{"on a node without a log", "kvm3", "target", []runtime.Object{source, target}},
	} {
		reader := NewBootLogReader("fjord-vms", fake.NewSimpleClientset(tc.pods...), instanceOn(tc.node))
		if pod, err := reader.launcherPod(context.Background(), "platform-web"); err != nil || pod != tc.want {
			t.Errorf("%s: got %q (%v), want %q", tc.name, pod, err, tc.want)
		}
	}
}

func TestBootLogReadsTheNewestLauncherPod(t *testing.T) {
	now := time.Now()
	client := fake.NewSimpleClientset(
		launcherPod("virt-launcher-web-old", "platform-web", now.Add(-time.Hour)),
		launcherPod("virt-launcher-web-new", "platform-web", now),
		launcherPod("virt-launcher-other", "platform-other", now),
	)
	reader := NewBootLogReader("fjord-vms", client, instanceOn(""))

	pod, err := reader.launcherPod(context.Background(), "platform-web")
	if err != nil {
		t.Fatalf("launcher pod: %v", err)
	}
	if pod != "virt-launcher-web-new" {
		t.Fatalf("expected the newest launcher pod, got %s", pod)
	}
	if _, err := reader.BootLog(context.Background(), "platform-web"); err != nil {
		t.Fatalf("boot log: %v", err)
	}
}

func TestBootLogWithoutLauncherPod(t *testing.T) {
	reader := NewBootLogReader("fjord-vms", fake.NewSimpleClientset(), instanceOn(""))
	if _, err := reader.BootLog(context.Background(), "platform-web"); !errors.Is(err, ErrBootLogUnavailable) {
		t.Fatalf("expected ErrBootLogUnavailable, got %v", err)
	}
}

func TestBootLogSkipsAPodThatIsStillStarting(t *testing.T) {
	now := time.Now()
	starting := launcherPod("virt-launcher-web-new", "platform-web", now)
	starting.Status.Phase = corev1.PodPending
	starting.Status.InitContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}

	reader := NewBootLogReader("fjord-vms", fake.NewSimpleClientset(starting), instanceOn(""))
	if _, err := reader.BootLog(context.Background(), "platform-web"); !errors.Is(err, ErrBootLogUnavailable) {
		t.Fatalf("a starting pod has no log yet; expected ErrBootLogUnavailable, got %v", err)
	}

	// While a restarted VM's new pod starts, the old one is still the one to read.
	old := launcherPod("virt-launcher-web-old", "platform-web", now.Add(-time.Hour))
	reader = NewBootLogReader("fjord-vms", fake.NewSimpleClientset(starting, old), instanceOn(""))
	if pod, err := reader.launcherPod(context.Background(), "platform-web"); err != nil || pod != "virt-launcher-web-old" {
		t.Fatalf("expected the running old pod, got %q (%v)", pod, err)
	}
}
