package kubevirt

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// metricsOf is what KubeVirt v1.9.1 says of a VM, with n in every value.
func metricsOf(namespace, name string, n int) string {
	labels := fmt.Sprintf(`kubernetes_vmi_label_odd="a\"},name=\"x\\",name=%q,namespace=%q,node="n1"`, name, namespace)
	return fmt.Sprintf(`# HELP kubevirt_vmi_cpu_usage_seconds_total Total CPU time spent in all modes (sum of both vcpu and hypervisor usage).
# TYPE kubevirt_vmi_cpu_usage_seconds_total counter
kubevirt_vmi_cpu_usage_seconds_total{%[1]s} %[2]d.5
kubevirt_vmi_cpu_user_usage_seconds_total{%[1]s} 99
kubevirt_vmi_memory_available_bytes{%[1]s} 4.0e+09
kubevirt_vmi_memory_usable_bytes{%[1]s} 3.0e+09
kubevirt_vmi_memory_resident_bytes{%[1]s} 5.0e+09
kubevirt_vmi_storage_read_traffic_bytes_total{drive="vda",%[1]s} %[2]d
kubevirt_vmi_storage_read_traffic_bytes_total{drive="vdb",%[1]s} 1000
kubevirt_vmi_storage_write_traffic_bytes_total{drive="vda",%[1]s} 1.5e+03
kubevirt_vmi_network_receive_bytes_total{interface="default",%[1]s} 7
kubevirt_vmi_network_transmit_bytes_total{interface="default",%[1]s} 8 1766870000000
`, labels, n)
}

func runningVMI(name, node, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": name, "namespace": "fjord-vms", "creationTimestamp": "2026-12-28T01:02:03Z"},
		"spec":     map[string]any{"domain": map[string]any{"cpu": map[string]any{"cores": int64(2)}}},
		"status":   map[string]any{"phase": phase, "nodeName": node},
	}}
}

func handlerPod(node, ip string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "virt-handler-" + node, "namespace": "kubevirt", "labels": map[string]any{"kubevirt.io": "virt-handler"}},
		"spec":     map[string]any{"nodeName": node},
		"status":   map[string]any{"phase": "Running", "podIP": ip},
	}}
}

func usageReader(t *testing.T, server *httptest.Server, objects ...runtime.Object) *UsageReader {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	objects = append(objects, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "kubevirt-ca", "namespace": "kubevirt"},
		"data": map[string]any{"ca-bundle": string(ca)},
	}})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		vmInstances: "VirtualMachineInstanceList", podsGVR: "PodList", configMapGVR: "ConfigMapList",
	}, objects...)
	reader := NewUsageReader("fjord-vms", client)
	_, reader.port, _ = net.SplitHostPort(server.Listener.Addr().String())
	reader.serverName = "example.com" // what the certificate of httptest is for
	return reader
}

func shown(s domain.VMUsageSample) string {
	out := fmt.Sprintf("%s %d", s.VMID, s.VCPUs)
	for _, n := range []*int64{s.CPUNanos, s.MemoryUsed, s.DiskRead, s.DiskWritten, s.NetReceived, s.NetSent} {
		if n == nil {
			out += " -"
		} else {
			out += fmt.Sprintf(" %d", *n)
		}
	}
	return out
}

func TestVirtualMachineUsage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			_, _ = w.Write([]byte("go_goroutines 9\n" + metricsOf("fjord-vms", "p-web", 3) + metricsOf("other", "p-web", 100) + metricsOf("fjord-vms", "p-off", 5) + metricsOf("fjord-vms", "p-gone", 5)))
		}
	}))
	defer server.Close()
	reader := usageReader(t, server, handlerPod("n1", "127.0.0.1"), handlerPod("n2", ""),
		runningVMI("p-web", "n1", "Running"), runningVMI("p-silent", "n1", "Running"), runningVMI("p-off", "n1", "Succeeded"),
		runningVMI("p-far", "n2", "Running"), runningVMI("p-new", "", "Scheduling"))
	samples, unread, err := reader.VirtualMachineUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range samples {
		got[s.VMID] = shown(s)
		if !s.StartedAt.Equal(time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)) {
			t.Errorf("%s was started %s", s.VMID, s.StartedAt)
		}
	}
	// The memory a VM takes up on the node, 5 GB here, is not what its guest uses.
	want := map[string]string{"p-web": "p-web 2 3500000000 1000000000 1003 1500 7 8", "p-silent": "p-silent 2 - - - - - -", "p-far": "p-far 2 - - - - - -"}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for vm, sample := range want {
		if got[vm] != sample {
			t.Errorf("got %q, want %q", got[vm], sample)
		}
	}
	if len(unread) != 1 || unread["n2"] == nil {
		t.Errorf("unread: %v", unread)
	}
}

func TestVirtualMachineUsageTrustsOnlyKubeVirt(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(metricsOf("fjord-vms", "p-web", 3)))
	}))
	defer server.Close()
	reader := usageReader(t, server, handlerPod("n1", "127.0.0.1"), runningVMI("p-web", "n1", "Running"))
	reader.serverName = virtHandlerName // the certificate is for another
	samples, unread, err := reader.VirtualMachineUsage(context.Background())
	if err != nil || len(samples) != 1 || samples[0].CPUNanos != nil || unread["n1"] == nil || !strings.Contains(unread["n1"].Error(), "certificate") {
		t.Errorf("%v %v %v", samples, unread, err)
	}
}

// An answer that breaks off must not leave half of it, which would look like a VM that has read little.
func TestVirtualMachineUsageOfHalfAnAnswer(t *testing.T) {
	all := metricsOf("fjord-vms", "p-web", 3)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(all)))
		_, _ = w.Write([]byte(all[:len(all)-200]))
	}))
	defer server.Close()
	reader := usageReader(t, server, handlerPod("n1", "127.0.0.1"), runningVMI("p-web", "n1", "Running"))
	samples, unread, err := reader.VirtualMachineUsage(context.Background())
	if err != nil || unread["n1"] == nil || shown(samples[0]) != "p-web 2 - - - - - -" {
		t.Errorf("%v %v %v", samples, unread, err)
	}
}

// As when an upgrade of KubeVirt has renamed what is read here.
func TestVirtualMachineUsageSaysWhenThereIsNone(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("go_goroutines 9\n"))
	}))
	defer server.Close()
	reader := usageReader(t, server, handlerPod("n1", "127.0.0.1"), runningVMI("p-web", "n1", "Running"))
	if samples, unread, err := reader.VirtualMachineUsage(context.Background()); err != nil || len(samples) != 1 || unread["n1"] == nil {
		t.Errorf("%v %v %v", samples, unread, err)
	}
}

// A VM that is being stopped may be gone by the time its node is asked, which is no failure.
func TestVirtualMachineUsageOfOneThatStops(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("go_goroutines 9\n"))
	}))
	defer server.Close()
	stopping := func(node string) *unstructured.Unstructured {
		vmi := runningVMI("p-stopping", node, "Running")
		now := metav1.Now()
		vmi.SetDeletionTimestamp(&now)
		return vmi
	}
	for _, test := range []struct {
		name   string
		status int
		vms    []runtime.Object
		unread bool
	}{
		{"alone", 200, []runtime.Object{stopping("n1")}, false},
		{"beside one that runs", 200, []runtime.Object{stopping("n1"), runningVMI("p-web", "n1", "Running")}, true},
		{"on a node that fails", 500, []runtime.Object{stopping("n1")}, true},
	} {
		status = test.status
		samples, unread, err := usageReader(t, server, append(test.vms, handlerPod("n1", "127.0.0.1"))...).VirtualMachineUsage(context.Background())
		if err != nil || len(samples) != len(test.vms) || (unread["n1"] != nil) != test.unread {
			t.Errorf("%s: %v %v %v", test.name, samples, unread, err)
		}
	}
}

func TestReadUsage(t *testing.T) {
	vm := func() map[string]*domain.VMUsageSample { return map[string]*domain.VMUsageSample{"v": {VMID: "v"}} }
	at := `{name="v",namespace="n"}`
	for _, c := range []struct{ name, metrics, want string }{
		{"no balloon driver", "kubevirt_vmi_cpu_usage_seconds_total" + at + " 1\nkubevirt_vmi_memory_resident_bytes" + at + " 9", "v 0 1000000000 - - - - -"},
		{"only the total", "kubevirt_vmi_memory_available_bytes" + at + " 9", "v 0 - - - - - -"},
		{"nothing", "", "v 0 - - - - - -"},
		{"zero is a value", "kubevirt_vmi_network_receive_bytes_total" + at + " 0", "v 0 - - - - 0 -"},
	} {
		vms := vm()
		if err := readUsage(strings.NewReader(c.metrics), "n", vms); err != nil || shown(*vms["v"]) != c.want {
			t.Errorf("%s: %s %v", c.name, shown(*vms["v"]), err)
		}
	}
	// What cannot be read of one VM leaves the others theirs, and is never a number.
	good := `kubevirt_vmi_cpu_usage_seconds_total{name="w",namespace="n"} 1` + "\n"
	long := strings.Repeat("x", 1<<20)
	for _, metrics := range []string{
		`kubevirt_vmi_cpu_usage_seconds_total{name="v`, `kubevirt_vmi_cpu_usage_seconds_total{name="v"}`,
		"kubevirt_vmi_cpu_usage_seconds_total" + at + " NaN", "kubevirt_vmi_cpu_usage_seconds_total" + at + " -1",
		"kubevirt_vmi_cpu_usage_seconds_total" + at + " 1e19", "kubevirt_vmi_network_receive_bytes_total" + at + " 1.8e+19",
		"kubevirt_vmi_memory_available_bytes" + at + " 1.8e+19\nkubevirt_vmi_memory_usable_bytes" + at + " 1",
		`kubevirt_vmi_other{path="` + long + `"} 1`, `kubevirt_vmi_cpu_usage_seconds_total{name="v",namespace="n",path="` + long + `"} 1`,
		strings.Repeat("kubevirt_vmi_other_of_something 1\n", 20<<20/34),
	} {
		for _, all := range []string{metrics + "\n" + good, good + metrics} {
			vms := vm()
			vms["w"] = &domain.VMUsageSample{VMID: "w"}
			if err := readUsage(strings.NewReader(all), "n", vms); err != nil || shown(*vms["w"]) != "w 0 1000000000 - - - - -" || shown(*vms["v"]) != "v 0 - - - - - -" {
				t.Errorf("%.60q: %s, %s, %v", metrics, shown(*vms["v"]), shown(*vms["w"]), err)
			}
		}
	}
	vms := vm()
	most := `kubevirt_vmi_network_receive_bytes_total{name="v",namespace="n",interface="%d"} 4.6e18` + "\n"
	if err := readUsage(strings.NewReader(fmt.Sprintf(most+most+most, 1, 2, 3)), "n", vms); err != nil || vms["v"].NetReceived == nil || *vms["v"].NetReceived != usageMax {
		t.Errorf("a sum over the most: %s, %v", shown(*vms["v"]), err)
	}
	endless := io.MultiReader(strings.NewReader(good), zeroes{})
	if err := readUsage(endless, "n", vm()); err == nil {
		t.Error("read without end")
	}
}

type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) { return len(p), nil }
