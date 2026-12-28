package kubevirt

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// ErrBootLogUnavailable is returned when the VM has no launcher pod, so it is not running and has no log.
var ErrBootLogUnavailable = errors.New("the virtual machine has no running instance")

const (
	// guestConsoleLogContainer is the virt-launcher sidecar that records the guest's serial console output.
	guestConsoleLogContainer = "guest-console-log"
	bootLogTailLines         = int64(500)
	bootLogMaxBytes          = 256 << 10
)

// BootLogReader reads a VM's serial console output since it last started, without logging in.
type BootLogReader struct {
	namespace string
	client    kubernetes.Interface
	instances dynamic.Interface
}

func NewBootLogReader(namespace string, client kubernetes.Interface, instances dynamic.Interface) *BootLogReader {
	return &BootLogReader{namespace: namespace, client: client, instances: instances}
}

// NewKubernetesBootLogReader builds a BootLogReader from a kubeconfig, or in-cluster config when empty.
func NewKubernetesBootLogReader(namespace string, kubeconfigPath string) (*BootLogReader, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	instances, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewBootLogReader(namespace, client, instances), nil
}

// BootLog returns the last lines of the guest console log.
func (r *BootLogReader) BootLog(ctx context.Context, vmID string) (string, error) {
	// The limit is for the cluster to begin its answer. The log itself may take longer.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	begin := time.AfterFunc(bootLogBegins, func() { cancel(errBootLogSilent) })
	defer begin.Stop()
	text, err := r.read(ctx, vmID, begin)
	if err != nil && context.Cause(ctx) == errBootLogSilent {
		return "", errBootLogSilent
	}
	return text, err
}

// bootLogBegins is how long the cluster has to begin to answer with a log.
const bootLogBegins = 3 * time.Second

var errBootLogSilent = errors.New("the cluster did not answer in time")

func (r *BootLogReader) read(ctx context.Context, vmID string, begin *time.Timer) (string, error) {
	pod, err := r.launcherPod(ctx, vmID)
	if err != nil {
		return "", err
	}
	// The kubelet applies a byte limit from the start of the tail, which would drop the newest lines, so
	// the tail is trimmed here instead.
	tail := bootLogTailLines
	stream, err := r.client.CoreV1().Pods(r.namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: guestConsoleLogContainer, TailLines: &tail,
	}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	begin.Stop()
	raw, err := io.ReadAll(stream)
	if len(raw) > bootLogMaxBytes {
		raw = raw[len(raw)-bootLogMaxBytes:]
	}
	return string(raw), err
}

// launcherPod finds the virt-launcher pod the VM runs in. A restarted VM briefly has an old one terminating, so it
// is the newest. A VM moving to another node has a second one there, with nothing in its log until the VM arrives, so
// among several it is the newest on the VM's node.
func (r *BootLogReader) launcherPod(ctx context.Context, vmID string) (string, error) {
	pods, err := r.client.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "kubevirt.io=virt-launcher,vm.kubevirt.io/name=" + vmID,
	})
	if err != nil {
		return "", err
	}
	var logging []*corev1.Pod
	for i := range pods.Items {
		if consoleLogStarted(&pods.Items[i]) { // else still starting, or serial console logging is off for this VM
			logging = append(logging, &pods.Items[i])
		}
	}
	if len(logging) == 0 {
		return "", ErrBootLogUnavailable
	}
	node := ""
	if len(logging) > 1 {
		vmi, err := r.instances.Resource(vmInstances).Namespace(r.namespace).Get(ctx, vmID, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
		if err == nil {
			node, _, _ = unstructured.NestedString(vmi.Object, "status", "nodeName")
		}
	}
	return slices.MaxFunc(logging, func(a, b *corev1.Pod) int {
		if onA, onB := a.Spec.NodeName == node, b.Spec.NodeName == node; onA != onB {
			if onA {
				return 1
			}
			return -1
		}
		return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
	}).Name, nil
}

// consoleLogStarted reports whether the pod runs and its guest-console-log container (a native sidecar in
// KubeVirt 1.9, so listed among the init containers) has started.
func consoleLogStarted(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if status.Name == guestConsoleLogContainer {
				return status.State.Running != nil
			}
		}
	}
	return false
}
