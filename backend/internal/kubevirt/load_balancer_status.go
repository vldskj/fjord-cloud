package kubevirt

import (
	"context"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var ovnIPs = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "ips"}

const (
	loadBalancerContainer = "haproxy"
	// loadBalancerLogSeconds covers a few rounds of target states, also while a reload fails, when 18 s went by between
	// two of them. Anything older may be of a target that has left the config since.
	loadBalancerLogSeconds = int64(40)
)

// SubnetAddresses returns the addresses kube-ovn has given out in a subnet, also those it keeps for VMs that
// are off, each with the name of the pod or VM that has it.
func (r *StatusReader) SubnetAddresses(ctx context.Context, subnet domain.Subnet) (map[string]string, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}
	list, err := r.client.Resource(ovnIPs).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	used := map[string]string{}
	for i := range list.Items {
		spec, _, _ := unstructured.NestedMap(list.Items[i].Object, "spec")
		if ip, _ := spec["v4IpAddress"].(string); ip != "" && spec["subnet"] == subnet.OVNSubnetName {
			used[ip], _ = spec["podName"].(string)
		}
	}
	return used, nil
}

// LoadBalancerState reads a load balancer's pod. That is only in the VPC, out of the API's reach, so what it tells comes
// from its log.
func (r *StatusReader) LoadBalancerState(ctx context.Context, lb domain.LoadBalancer) (domain.LoadBalancerState, error) {
	targets := map[string]string{}
	state := domain.LoadBalancerState{Targets: targets}
	for _, l := range lb.Listeners {
		for _, t := range l.Targets {
			targets[fmt.Sprintf("%d/%s", l.Port, t.ID())] = "unknown"
		}
	}
	if r == nil || r.pods == nil {
		return state, nil
	}
	pods := r.pods.CoreV1().Pods(r.namespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: loadBalancerIDLabel + "=" + lb.ID})
	if err != nil {
		return state, err
	}
	pod := ""
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp == nil && podReady(&list.Items[i]) {
			pod = list.Items[i].Name
		}
	}
	if pod == "" {
		return state, nil
	}
	state.Ready = true
	since := loadBalancerLogSeconds
	// Two rounds of every target, so a round that is just being written does not hide any.
	tail := int64(200 + 2*len(targets))
	raw, err := pods.GetLogs(pod, &corev1.PodLogOptions{Container: loadBalancerContainer, SinceSeconds: &since, TailLines: &tail}).Stream(ctx)
	if err != nil {
		return state, err
	}
	defer raw.Close()
	log, err := io.ReadAll(raw)
	if err != nil {
		return state, err
	}
	said := parseLoadBalancerLog(string(log))
	for key, target := range said.targets {
		if _, ok := targets[key]; ok {
			targets[key] = target
		}
	}
	state.ConfigStale = said.config == "stale"
	return state, nil
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

type loadBalancerLog struct {
	targets map[string]string
	config  string // applied, stale, or empty when nothing is said, as by the script of an older version
}

// parseLoadBalancerLog reads the lines loadBalancerScript prints; the last one of a target counts. HAProxy
// adds a count to a state that is about to change, such as "UP 1/3".
func parseLoadBalancerLog(log string) loadBalancerLog {
	states, config := map[string]string{}, ""
	for _, line := range strings.Split(log, "\n") {
		line, ok := strings.CutPrefix(line, "KLB ")
		if !ok {
			continue
		}
		key, state, ok := strings.Cut(line, " ")
		switch {
		case !ok:
		case key == "config":
			config = state
		case strings.HasPrefix(state, "UP"):
			states[key] = "healthy"
		case strings.HasPrefix(state, "DOWN"):
			states[key] = "unhealthy"
		default:
			states[key] = "unknown"
		}
	}
	return loadBalancerLog{states, config}
}
