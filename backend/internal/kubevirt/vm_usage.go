package kubevirt

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const (
	kubevirtNamespace = "kubevirt"
	kubevirtCA        = "kubevirt-ca"
	// virtHandlerName is what the certificate of every virt-handler is for, whatever the address of its pod.
	virtHandlerName = "virt-handler." + kubevirtNamespace + ".svc"
	virtHandlerPort = "8443"
	// nodeUsageWait bounds reading one node. KubeVirt itself waits 10 seconds for a VM that does not answer, and then
	// leaves it out.
	nodeUsageWait = 15 * time.Second
	// nodeUsageMaxBytes bounds the answer of one node, which is read a line at a time. Without a VM it was under 200 KB.
	nodeUsageMaxBytes = 256 << 20
	// usageLineMaxBytes is longer than any line that is read here; longer ones are skipped.
	usageLineMaxBytes = 64 << 10
	// usageMax is more than any count can be, and fits an int64.
	usageMax = 1 << 62
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

// UsageReader reads what the running VMs use from the virt-handler of each node.
type UsageReader struct {
	namespace string
	client    dynamic.Interface
	// Those of the constants, but in tests.
	port, serverName string
}

func NewUsageReader(namespace string, client dynamic.Interface) *UsageReader {
	return &UsageReader{namespace: namespace, client: client, port: virtHandlerPort, serverName: virtHandlerName}
}

// NewDynamicUsageReader builds a UsageReader with a client from the kubeconfig (in-cluster when empty).
func NewDynamicUsageReader(namespace, kubeconfigPath string) (*UsageReader, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewUsageReader(namespace, client), nil
}

// VirtualMachineUsage returns what each running VM has used until now. When it cannot tell which run, it returns none
// and an error. Otherwise all that run are there: those that could not be read have no values, and unread says why, by
// node.
func (r *UsageReader) VirtualMachineUsage(ctx context.Context) (samples []domain.VMUsageSample, unread map[string]error, err error) {
	list, err := r.client.Resource(vmInstances).Namespace(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list running vms: %w", err)
	}
	nodes := map[string]map[string]*domain.VMUsageSample{}
	staying := map[string]bool{}                               // the nodes with a VM that is not being stopped
	samples = make([]domain.VMUsageSample, 0, len(list.Items)) // room for all, as nodes points into it
	for i := range list.Items {
		vmi := &list.Items[i]
		node := statusField(vmi, "nodeName")
		if statusField(vmi, "phase") != "Running" || node == "" {
			continue
		}
		samples = append(samples, domain.VMUsageSample{VMID: vmi.GetName(), StartedAt: vmi.GetCreationTimestamp().Time, VCPUs: vcpus(vmi)})
		if nodes[node] == nil {
			nodes[node] = map[string]*domain.VMUsageSample{}
		}
		nodes[node][vmi.GetName()] = &samples[len(samples)-1]
		staying[node] = staying[node] || vmi.GetDeletionTimestamp() == nil
	}
	if len(nodes) == 0 {
		return samples, nil, nil
	}
	unread = map[string]error{}
	addresses, client, err := r.handlers(ctx)
	if err != nil {
		unread["all nodes"] = err
		return samples, unread, nil
	}
	defer client.CloseIdleConnections()
	names, errs := make([]string, 0, len(nodes)), make([]error, len(nodes))
	var reads []func()
	for node, vms := range nodes {
		i := len(names)
		names = append(names, node)
		errs[i] = errors.New("reading it did not end") // stays when it panics
		reads = append(reads, func() { errs[i] = r.readNode(ctx, client, addresses[node], vms) })
	}
	together(reads...)
	for i, err := range errs {
		if err != nil {
			// A VM being stopped may have ended since it was listed: then there is nothing to tell.
			if !errors.Is(err, errToldNothing) || staying[names[i]] {
				unread[names[i]] = err
			}
			for _, sample := range nodes[names[i]] {
				*sample = domain.VMUsageSample{VMID: sample.VMID, StartedAt: sample.StartedAt, VCPUs: sample.VCPUs}
			}
		}
	}
	return samples, unread, nil
}

// vcpus is how many a VM has. KubeVirt takes what is not set as 1.
func vcpus(vmi *unstructured.Unstructured) int {
	count := 1
	for _, field := range []string{"sockets", "cores", "threads"} {
		if n, _, _ := unstructured.NestedInt64(vmi.Object, "spec", "domain", "cpu", field); n > 0 {
			count *= int(n)
		}
	}
	return count
}

// handlers returns the address of the virt-handler of each node, and a client that trusts only KubeVirt's own
// certificates. KubeVirt renews its CA, so it is read every time.
func (r *UsageReader) handlers(ctx context.Context) (map[string]string, *http.Client, error) {
	pods, err := r.client.Resource(podsGVR).Namespace(kubevirtNamespace).List(ctx, metav1.ListOptions{LabelSelector: "kubevirt.io=virt-handler"})
	if err != nil {
		return nil, nil, fmt.Errorf("list virt-handlers: %w", err)
	}
	addresses := map[string]string{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		node, _, _ := unstructured.NestedString(pod.Object, "spec", "nodeName")
		if ip := statusField(pod, "podIP"); ip != "" && statusField(pod, "phase") == "Running" {
			addresses[node] = ip
		}
	}
	ca, err := r.client.Resource(configMapGVR).Namespace(kubevirtNamespace).Get(ctx, kubevirtCA, metav1.GetOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("kubevirt CA: %w", err)
	}
	bundle, _, _ := unstructured.NestedString(ca.Object, "data", "ca-bundle")
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(bundle)) {
		return nil, nil, errors.New("kubevirt CA: no certificate in " + kubevirtCA)
	}
	return addresses, &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: r.serverName, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

var errToldNothing = errors.New("virt-handler told nothing")

func (r *UsageReader) readNode(ctx context.Context, client *http.Client, address string, vms map[string]*domain.VMUsageSample) error {
	if address == "" {
		return errors.New("no virt-handler runs there")
	}
	ctx, cancel := context.WithTimeout(ctx, nodeUsageWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(address, r.port)+"/metrics", nil)
	if err != nil {
		return err
	}
	asked := time.Now()
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("virt-handler answered %s", response.Status)
	}
	if err := readUsage(response.Body, r.namespace, vms); err != nil {
		return err
	}
	told := false
	for _, sample := range vms {
		sample.CountedAt = &asked
		told = told || sample.CPUNanos != nil
	}
	if told {
		return nil
	}
	return fmt.Errorf("%w of the %d VMs there", errToldNothing, len(vms))
}

// readUsage fills in the samples of vms, by name, from metrics in the text format of Prometheus. What the metrics do
// not have stays nil. Disks and network interfaces are added up. A line that cannot be read is left out by itself: it
// may be of one VM, and the others are not to miss theirs for it. Only an answer that breaks off counts as none.
func readUsage(metrics io.Reader, namespace string, vms map[string]*domain.VMUsageSample) error {
	limited := &io.LimitedReader{R: metrics, N: nodeUsageMaxBytes + 1}
	lines := bufio.NewReaderSize(limited, usageLineMaxBytes)
	available, usable := map[string]float64{}, map[string]float64{}
	for end := false; !end; {
		read, err := lines.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = lines.ReadSlice('\n')
			}
			read = nil
		}
		if err != nil && err != io.EOF {
			return err
		}
		end = err == io.EOF
		if !bytes.HasPrefix(read, []byte("kubevirt_vmi_")) {
			continue
		}
		line := string(read)
		name, rest, _ := strings.Cut(line, "{")
		scale := 1.0
		var into func(*domain.VMUsageSample) **int64
		var memory map[string]float64
		switch name {
		case "kubevirt_vmi_cpu_usage_seconds_total":
			into, scale = func(s *domain.VMUsageSample) **int64 { return &s.CPUNanos }, float64(time.Second)
		case "kubevirt_vmi_storage_read_traffic_bytes_total":
			into = func(s *domain.VMUsageSample) **int64 { return &s.DiskRead }
		case "kubevirt_vmi_storage_write_traffic_bytes_total":
			into = func(s *domain.VMUsageSample) **int64 { return &s.DiskWritten }
		case "kubevirt_vmi_network_receive_bytes_total":
			into = func(s *domain.VMUsageSample) **int64 { return &s.NetReceived }
		case "kubevirt_vmi_network_transmit_bytes_total":
			into = func(s *domain.VMUsageSample) **int64 { return &s.NetSent }
		case "kubevirt_vmi_memory_available_bytes":
			memory = available
		case "kubevirt_vmi_memory_usable_bytes":
			memory = usable
		default:
			continue
		}
		labels, value, err := metricLine(rest)
		if err != nil || value*scale >= usageMax {
			continue
		}
		vm := vms[labels["name"]]
		if vm == nil || labels["namespace"] != namespace {
			continue
		}
		if memory != nil {
			memory[labels["name"]] = value
			continue
		}
		count := into(vm)
		if *count == nil {
			*count = new(int64)
		}
		**count = min(**count+int64(value*scale), usageMax) // two of up to usageMax still fit
	}
	if limited.N <= 0 {
		return fmt.Errorf("the metrics are over %d bytes", nodeUsageMaxBytes)
	}
	// The guest tells how much it has and how much of that new programs could get. Without its balloon driver there is
	// neither, and what the VM takes up on the node is not what the guest uses.
	for name, all := range available {
		if free, ok := usable[name]; ok && free <= all {
			used := int64(all - free)
			vms[name].MemoryUsed = &used
		}
	}
	return nil
}

// metricLine reads what follows the name and "{" of a metric: labels, "}" and the value.
func metricLine(rest string) (map[string]string, float64, error) {
	bad := errors.New("unexpected format")
	labels := map[string]string{}
	for !strings.HasPrefix(rest, "}") {
		label, after, ok := strings.Cut(rest, `="`)
		if !ok {
			return nil, 0, bad
		}
		var value strings.Builder
		end := -1
		for i := 0; i < len(after); i++ {
			if after[i] == '"' {
				end = i
				break
			}
			if after[i] == '\\' && i+1 < len(after) {
				i++
				if after[i] == 'n' {
					value.WriteByte('\n')
					continue
				}
			}
			value.WriteByte(after[i])
		}
		if end < 0 {
			return nil, 0, bad
		}
		labels[label] = value.String()
		rest = strings.TrimPrefix(after[end+1:], ",")
	}
	fields := strings.Fields(rest[1:]) // a time may follow the value
	if len(fields) == 0 {
		return nil, 0, bad
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil, 0, bad
	}
	return labels, value, nil
}
