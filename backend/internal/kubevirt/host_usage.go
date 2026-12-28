package kubevirt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const (
	kubeletPort = "10250"
	// kubeletMaxBytes bounds the answer of one node, which was under 200 KB with a few dozen pods.
	kubeletMaxBytes = 16 << 20

	// The account whose token kubelets get. It may read what nodes use and nothing else, as whoever answers at a
	// node's address gets the token where certificates are not checked. The API's own never goes there.
	hostStatsNamespace = "fjord-system"
	hostStatsAccount   = "fjord-host-stats"
	hostStatsTokenFor  = 10 * time.Minute // the shortest there is
	hostStatsTokenLeft = 2 * time.Minute  // when a new one is asked for
)

var serviceAccounts = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}

// HostUsageReader reads what the hosts use from the kubelet of each.
type HostUsageReader struct {
	status *StatusReader
	client dynamic.Interface
	http   *http.Client
	port   string // kubeletPort, but in tests
	probe  claimKey

	mu         sync.Mutex
	token      string
	tokenUntil time.Time
}

// claimKey is a volume claim.
type claimKey struct{ namespace, name string }

// UseStorageProbe names a volume claim, as "namespace/name", that is always mounted by some pod. When it is of the
// storage class VMs' disks are made in, it tells how full the storage is also while no VM is on. Empty is none.
func (r *HostUsageReader) UseStorageProbe(claim string) error {
	if claim == "" {
		return nil
	}
	namespace, name, _ := strings.Cut(claim, "/")
	if namespace == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("the storage's volume claim must be namespace/name, not %q", claim)
	}
	r.probe = claimKey{namespace, name}
	return nil
}

// NewDynamicHostUsageReader builds a HostUsageReader that trusts the cluster's CA. insecure takes any certificate.
func NewDynamicHostUsageReader(status *StatusReader, kubeconfigPath string, insecure bool) (*HostUsageReader, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	ca := cfg.CAData
	if len(ca) == 0 && cfg.CAFile != "" {
		if ca, err = os.ReadFile(cfg.CAFile); err != nil {
			return nil, fmt.Errorf("cluster CA: %w", err)
		}
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newHostUsageReader(status, client, ca, insecure), nil
}

// newHostUsageReader makes the client for kubelets from nothing: one made from the API's own would send its token.
func newHostUsageReader(status *StatusReader, client dynamic.Interface, ca []byte, insecure bool) *HostUsageReader {
	pool := x509.NewCertPool() // without a certificate in it, it trusts nobody
	pool.AppendCertsFromPEM(ca)
	return &HostUsageReader{status: status, client: client, port: kubeletPort, http: &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true, // a round is a minute, and a node's address may be another's by then
			TLSClientConfig:   &tls.Config{RootCAs: pool, InsecureSkipVerify: insecure, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// HostUsage returns what each host uses. When it cannot tell which there are, it returns none and an error. Otherwise
// all are there: those that could not be read have no values, and unread says why, by host. storage is nil when no host
// told of it.
func (r *HostUsageReader) HostUsage(ctx context.Context) (samples []domain.HostUsageSample, storage *domain.StorageUsage, unread map[string]error, err error) {
	hosts, err := r.status.hosts(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	samples = make([]domain.HostUsageSample, len(hosts))
	for i, host := range hosts {
		samples[i] = domain.HostUsageSample{Host: host.Name, Answered: host.Status != domain.HostNoAnswer, Cores: host.Cores}
	}
	unread = map[string]error{}
	var token string
	var disks map[claimKey]int64
	var tokenErr, disksErr error
	together(
		func() { token, tokenErr = r.hostStatsToken(ctx) },
		func() { disks, disksErr = r.sharedDisks(ctx) },
	)
	if disksErr != nil {
		unread["storage"] = disksErr
	}
	if tokenErr != nil {
		unread["all hosts"] = tokenErr
		return samples, nil, unread, nil
	}
	probe := map[claimKey]int64{}
	if size, ok := disks[r.probe]; ok {
		probe[r.probe] = size
	}
	errs, stores, probes := make([]error, len(hosts)), make([]*domain.StorageUsage, len(hosts)), make([]*domain.StorageUsage, len(hosts))
	var reads []func()
	for i, host := range hosts {
		if !samples[i].Answered {
			continue
		}
		errs[i] = errors.New("reading it did not end") // stays when it panics
		reads = append(reads, func() {
			var summary kubeletSummary
			if summary, errs[i] = r.summary(ctx, host.Address, token); errs[i] == nil {
				summary.into(&samples[i], host.MemoryCapacity)
				stores[i], probes[i] = summary.storage(disks), summary.storage(probe)
				if samples[i].CPUNanos == nil && samples[i].MemoryUsed == nil && samples[i].DiskUsed == nil {
					errs[i] = errors.New("its kubelet told nothing of what it uses")
				}
			}
		})
	}
	together(reads...)
	for i, err := range errs {
		if err != nil {
			unread[hosts[i].Name] = err
		}
	}
	// The same volume each time where there is one: a driver may tell of each as it was at another moment.
	if storage = biggest(probes); storage == nil {
		storage = biggest(stores)
	}
	return samples, storage, unread, nil
}

func biggest(stores []*domain.StorageUsage) (found *domain.StorageUsage) {
	for _, s := range stores {
		if s != nil && (found == nil || s.TotalBytes > found.TotalBytes) {
			found = s
		}
	}
	return found
}

// hostStatsToken returns a token of hostStatsAccount, the last one while it holds.
func (r *HostUsageReader) hostStatsToken(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Until(r.tokenUntil) > hostStatsTokenLeft {
		return r.token, nil
	}
	answer, err := r.client.Resource(serviceAccounts).Namespace(hostStatsNamespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest",
		"metadata": map[string]any{"name": hostStatsAccount, "namespace": hostStatsNamespace},
		"spec":     map[string]any{"expirationSeconds": int64(hostStatsTokenFor / time.Second)},
	}}, metav1.CreateOptions{}, "token")
	if err != nil {
		return "", fmt.Errorf("token of %s: %w", hostStatsAccount, err)
	}
	token := statusField(answer, "token")
	until, err := time.Parse(time.RFC3339, statusField(answer, "expirationTimestamp"))
	if token == "" || err != nil {
		return "", fmt.Errorf("token of %s: the cluster gave none", hostStatsAccount)
	}
	r.token, r.tokenUntil = token, until
	return token, nil
}

// sharedDisks returns how much was asked for by each volume claim in the storage class VMs' disks are made in, of the
// VMs' and the probe. With an error it has those that could be read.
func (r *HostUsageReader) sharedDisks(ctx context.Context) (map[claimKey]int64, error) {
	var claims []unstructured.Unstructured
	var listErr, probeErr error
	if list, err := r.client.Resource(pvcGVR).Namespace(r.status.namespace).List(ctx, metav1.ListOptions{}); err == nil {
		claims = list.Items
	} else {
		listErr = fmt.Errorf("list volume claims: %w", err)
	}
	if r.probe != (claimKey{}) {
		if claim, err := r.client.Resource(pvcGVR).Namespace(r.probe.namespace).Get(ctx, r.probe.name, metav1.GetOptions{}); err == nil {
			claims = append(claims, *claim)
		} else {
			probeErr = fmt.Errorf("the storage's volume claim: %w", err)
		}
	}
	asked := map[claimKey]int64{}
	for _, claim := range claims {
		class, _, _ := unstructured.NestedString(claim.Object, "spec", "storageClassName")
		size, _, _ := unstructured.NestedString(claim.Object, "spec", "resources", "requests", "storage")
		if quantity, err := resource.ParseQuantity(size); err == nil && class == r.status.storageClassName {
			asked[claimKey{claim.GetNamespace(), claim.GetName()}] = quantity.Value()
		}
	}
	return asked, errors.Join(listErr, probeErr)
}

// kubeletSummary is the part of a kubelet's /stats/summary that is of use here. The rest names every pod of the node.
type kubeletSummary struct {
	Node struct {
		CPU struct {
			// Time is when the kubelet counted, up to 15 seconds ago, in whole seconds.
			Time  string       `json:"time"`
			Nanos *json.Number `json:"usageCoreNanoSeconds"`
		} `json:"cpu"`
		Memory struct {
			WorkingSet *json.Number `json:"workingSetBytes"`
		} `json:"memory"`
		FS kubeletFS `json:"fs"`
	} `json:"node"`
	Pods []struct {
		Volumes []struct {
			kubeletFS
			Claim *struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"pvcRef"`
		} `json:"volume"`
	} `json:"pods"`
}

type kubeletFS struct {
	Available *json.Number `json:"availableBytes"`
	Capacity  *json.Number `json:"capacityBytes"`
}

// count is a number a kubelet told, or nil when it cannot be one of ours: they are unsigned there.
func count(number *json.Number) *int64 {
	if number == nil {
		return nil
	}
	value, err := number.Int64()
	if err != nil || value < 0 {
		return nil
	}
	return &value
}

// usage is how much of a file system is taken, also by what is kept for root, and how big it is.
func (f kubeletFS) usage() (used, total *int64) {
	free, all := count(f.Available), count(f.Capacity)
	if free == nil || all == nil || *all == 0 || *free > *all {
		return nil, nil
	}
	taken := *all - *free
	return &taken, all
}

func (s kubeletSummary) into(sample *domain.HostUsageSample, memory int64) {
	sample.CPUNanos = count(s.Node.CPU.Nanos)
	if at, err := time.Parse(time.RFC3339, s.Node.CPU.Time); err == nil {
		sample.CountedAt = &at
	}
	if used := count(s.Node.Memory.WorkingSet); used != nil && *used <= memory {
		sample.MemoryUsed, sample.MemoryTotal = used, &memory
	}
	sample.DiskUsed, sample.DiskTotal = s.Node.FS.usage()
}

// storage finds how full the storage under the volumes of asked is. On a file server every volume is as big as the whole; on
// others a volume is only itself, which says nothing of the rest, so only one far bigger than was asked for counts.
func (s kubeletSummary) storage(asked map[claimKey]int64) *domain.StorageUsage {
	var found *domain.StorageUsage
	for _, pod := range s.Pods {
		for _, volume := range pod.Volumes {
			if volume.Claim == nil {
				continue
			}
			size, ours := asked[claimKey{volume.Claim.Namespace, volume.Claim.Name}]
			used, total := volume.usage()
			if !ours || used == nil || *total/2 <= size || (found != nil && found.TotalBytes >= *total) {
				continue
			}
			found = &domain.StorageUsage{UsedBytes: *used, TotalBytes: *total}
		}
	}
	return found
}

// summary asks the kubelet at an address what its node uses. Errors have nothing of the answer, nor the token.
func (r *HostUsageReader) summary(ctx context.Context, address, token string) (summary kubeletSummary, err error) {
	if net.ParseIP(address) == nil {
		return summary, errors.New("the cluster has no address of it")
	}
	ctx, cancel := context.WithTimeout(ctx, nodeUsageWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(address, r.port)+"/stats/summary", nil)
	if err != nil {
		return summary, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := r.http.Do(request)
	if err != nil {
		var untrusted *tls.CertificateVerificationError
		if errors.As(err, &untrusted) {
			return summary, fmt.Errorf("its kubelet has a certificate the cluster CA did not sign (FJORD_KUBELET_INSECURE_TLS): %w", err)
		}
		return summary, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return summary, fmt.Errorf("its kubelet answered %d", response.StatusCode)
	}
	limited := &io.LimitedReader{R: response.Body, N: kubeletMaxBytes + 1}
	if err := json.NewDecoder(limited).Decode(&summary); err != nil {
		if limited.N <= 0 {
			return kubeletSummary{}, fmt.Errorf("its kubelet's answer is over %d bytes", kubeletMaxBytes)
		}
		return kubeletSummary{}, errors.New("its kubelet's answer cannot be read")
	}
	return summary, nil
}
