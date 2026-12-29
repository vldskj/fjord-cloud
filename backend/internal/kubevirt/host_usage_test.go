package kubevirt

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const gib = int64(1) << 30

// summaryOf is what a kubelet says, with some of what is of no use here.
func summaryOf(cpu, memory, free, capacity string) string {
	return fmt.Sprintf(`{"node":{"nodeName":"n1","startTime":"2026-12-01T00:00:00Z","systemContainers":[{"name":"kubelet"}],
"cpu":{"time":"2026-12-28T01:00:00Z","usageNanoCores":5,"usageCoreNanoSeconds":%s},"memory":{"usageBytes":9,"workingSetBytes":%s},
"fs":{"availableBytes":%s,"capacityBytes":%s,"usedBytes":1}},"pods":[
{"podRef":{"name":"web","namespace":"fjord-vms"},"volume":[{"name":"tmp","availableBytes":1,"capacityBytes":9000000000000},
{"name":"disk","availableBytes":900000000000,"capacityBytes":1000000000000,"pvcRef":{"name":"web","namespace":"fjord-vms"}},
{"name":"own","availableBytes":1,"capacityBytes":2147483648,"pvcRef":{"name":"small","namespace":"fjord-vms"}},
{"name":"else","availableBytes":1,"capacityBytes":8000000000000,"pvcRef":{"name":"web","namespace":"other"}},
{"name":"class","availableBytes":1,"capacityBytes":8000000000000,"pvcRef":{"name":"slow","namespace":"fjord-vms"}}]}]}`, cpu, memory, free, capacity)
}

func usedNode(name, ip string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": name},
		"status": map[string]any{
			"capacity":   map[string]any{"cpu": "4", "memory": "8Gi"},
			"addresses":  []any{map[string]any{"type": "Hostname", "address": name}, map[string]any{"type": "InternalIP", "address": ip}},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
}

func claim(name, class string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		"spec": map[string]any{"storageClassName": class, "resources": map[string]any{"requests": map[string]any{"storage": "2Gi"}}},
	}}
}

// hostUsageReader reads nodes whose kubelets are all server. trusted says whether the cluster's CA signed its
// certificate. tokens counts how many were asked for.
func hostUsageReader(t *testing.T, server *httptest.Server, trusted, insecure bool, tokens *atomic.Int32, objects ...runtime.Object) *HostUsageReader {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		clusterNodes: "NodeList", leases: "LeaseList", pvcGVR: "PersistentVolumeClaimList",
	}, objects...)
	client.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" || action.GetNamespace() != "fjord-system" {
			return true, nil, errors.New("not a token")
		}
		n := tokens.Add(1)
		return true, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest",
			"status": map[string]any{"token": fmt.Sprintf("stats-%d", n), "expirationTimestamp": time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)},
		}}, nil
	})
	var ca []byte
	if trusted {
		ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	}
	status := NewStatusReader("fjord-vms", "fast", client)
	storages, err := NewStorages(status, "")
	if err != nil {
		t.Fatal(err)
	}
	reader := newHostUsageReader(status, storages, client, ca, insecure)
	_, reader.port, _ = net.SplitHostPort(server.Listener.Addr().String())
	return reader
}

func TestHostUsage(t *testing.T) {
	var asked, tokens atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Method != "GET" || r.URL.String() != "/stats/summary" || r.Header.Get("Authorization") != "Bearer stats-1" {
			t.Errorf("%s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(summaryOf("7000000000", "3221225472", "40", "100")))
	}))
	defer server.Close()
	reader := hostUsageReader(t, server, true, false, &tokens, usedNode("n1", "127.0.0.1"), usedNode("n2", "not an address"), usedNode("off", "127.0.0.1"),
		leaseOf(t, "off", time.Hour), claim("web", "fast"), claim("small", "fast"), claim("slow", "slow"))
	for range 2 { // the token is used again
		samples, storages, unread, err := reader.HostUsage(context.Background())
		if err != nil || len(samples) != 3 {
			t.Fatalf("%v %v", samples, err)
		}
		n1, n2, off := samples[0], samples[1], samples[2]
		if n1.Host != "n1" || !n1.Answered || n1.Cores != 4 || !n1.CountedAt.Equal(time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)) || *n1.CPUNanos != 7e9 || *n1.MemoryUsed != 3*gib || *n1.MemoryTotal != 8*gib || *n1.DiskUsed != 60 || *n1.DiskTotal != 100 {
			t.Errorf("n1: %+v", n1)
		}
		if !n2.Answered || n2.CPUNanos != nil || unread["n2"] == nil {
			t.Errorf("n2: %+v %v", n2, unread)
		}
		if off.Answered || off.CPUNanos != nil || unread["off"] != nil {
			t.Errorf("off: %+v %v", off, unread)
		}
		// Of all the volumes only one is ours, in the class of VMs' disks and as big as a server.
		if len(storages) != 1 || storages[0] != (domain.StorageUsage{Storage: "fast", TotalBytes: 1e12, UsedBytes: 1e11}) {
			t.Errorf("storages: %+v", storages)
		}
	}
	if asked.Load() != 2 || tokens.Load() != 1 {
		t.Errorf("asked kubelets %d times with %d tokens", asked.Load(), tokens.Load())
	}
}

// Whoever answers at a node's address without the cluster's certificate does not get to see the token.
func TestHostUsageSendsNoTokenToStrangers(t *testing.T) {
	var asked, tokens atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(summaryOf("1", "1", "1", "2")))
	}))
	defer server.Close()
	samples, _, unread, err := hostUsageReader(t, server, false, false, &tokens, usedNode("n1", "127.0.0.1")).HostUsage(context.Background())
	if err != nil || len(samples) != 1 || samples[0].CPUNanos != nil || unread["n1"] == nil || !strings.Contains(unread["n1"].Error(), "FJORD_KUBELET_INSECURE_TLS") {
		t.Errorf("%+v %v %v", samples, unread, err)
	}
	if asked.Load() != 0 {
		t.Error("a request was sent")
	}
	if samples, _, unread, _ := hostUsageReader(t, server, false, true, &tokens, usedNode("n1", "127.0.0.1")).HostUsage(context.Background()); samples[0].CPUNanos == nil {
		t.Errorf("when told not to check: %v", unread)
	}
}

func TestHostUsageFollowsNoRedirect(t *testing.T) {
	var elsewhere, tokens atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	server := httptest.NewTLSServer(http.RedirectHandler(other.URL+"/stats/summary", http.StatusFound))
	defer server.Close()
	_, _, unread, _ := hostUsageReader(t, server, true, true, &tokens, usedNode("n1", "127.0.0.1")).HostUsage(context.Background())
	if elsewhere.Load() != 0 || unread["n1"] == nil {
		t.Errorf("went elsewhere %d times: %v", elsewhere.Load(), unread)
	}
}

func TestHostUsageOfOddAnswers(t *testing.T) {
	var answer string
	status := http.StatusOK
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()
	var tokens atomic.Int32
	reader := hostUsageReader(t, server, true, false, &tokens, usedNode("n1", "127.0.0.1"))
	for _, test := range []struct {
		name, answer      string
		status            int
		cpu, memory, disk bool
	}{
		{"all is well", summaryOf("1", "1", "1", "2"), 200, true, true, true},
		{"negative", summaryOf("-1", "1", "-1", "2"), 200, false, true, false},
		{"more than an int64", summaryOf("18446744073709551615", "1", "1", "2"), 200, false, true, true},
		{"more than there is", summaryOf("1", "8589934593", "3", "2"), 200, true, false, false},
		{"nothing", `{"node":{},"pods":[]}`, 200, false, false, false},
		{"half", summaryOf("1", "1", "1", "2")[:200], 200, false, false, false},
		{"refused", "stats-1 is not allowed", 403, false, false, false},
	} {
		answer, status = test.answer, test.status
		samples, _, unread, err := reader.HostUsage(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		s := samples[0]
		if (s.CPUNanos != nil) != test.cpu || (s.MemoryUsed != nil) != test.memory || (s.DiskUsed != nil) != test.disk {
			t.Errorf("%s: %+v", test.name, s)
		}
		if none := !test.cpu && !test.memory && !test.disk; (unread["n1"] != nil) != none {
			t.Errorf("%s: unread %v", test.name, unread)
		} else if none && strings.Contains(unread["n1"].Error(), "stats-1") {
			t.Errorf("%s: the error repeats the answer: %v", test.name, unread["n1"])
		}
	}
}

// The account whose token goes to kubelets reads what nodes use and nothing else, and the API gets tokens of no other.
func TestHostStatsAccount(t *testing.T) {
	var raw []byte // every manifest there is, whichever gets deployed
	if err := filepath.WalkDir("../../../deploy", func(path string, _ os.DirEntry, err error) error {
		if err != nil || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return err
		}
		text, err := os.ReadFile(path)
		raw = append(append(raw, "\n---\n"...), text...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	roles, bound := map[string][]rbacv1.PolicyRule{}, []string{}
	var account *corev1.ServiceAccount
	for _, document := range strings.Split(string(raw), "\n---\n") {
		var role rbacv1.Role
		if err := yaml.Unmarshal([]byte(document), &role); err != nil {
			t.Fatal(err)
		}
		switch role.Kind {
		case "Role", "ClusterRole":
			roles[role.Namespace+"/"+role.Name] = role.Rules
		case "RoleBinding", "ClusterRoleBinding":
			var binding rbacv1.RoleBinding
			if err := yaml.Unmarshal([]byte(document), &binding); err != nil {
				t.Fatal(err)
			}
			for _, subject := range binding.Subjects {
				if subject.Name == hostStatsAccount || subject.Kind != "ServiceAccount" {
					bound = append(bound, binding.RoleRef.Name)
				}
			}
		case "ServiceAccount":
			if role.Name == hostStatsAccount {
				account = &corev1.ServiceAccount{}
				if err := yaml.Unmarshal([]byte(document), account); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if account == nil || account.Namespace != hostStatsNamespace || account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Errorf("account: %+v", account)
	}
	if fmt.Sprint(bound) != "[fjord-host-stats]" {
		t.Errorf("it is bound to %v", bound)
	}
	if got := fmt.Sprintf("%+v", roles["/fjord-host-stats"]); got != fmt.Sprintf("%+v", []rbacv1.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"nodes/stats"}}}) {
		t.Errorf("it may %s", got)
	}
	found := false
	for name, rules := range roles {
		for _, rule := range rules {
			if strings.Contains(strings.Join(slices.Concat(rule.APIGroups, rule.Resources, rule.Verbs), " "), "*") {
				t.Errorf("%s has a wildcard, which gives tokens too: %+v", name, rule)
			}
			if strings.Contains(strings.Join(rule.Resources, " "), "serviceaccounts") {
				found = true
				if fmt.Sprint(rule.Resources, rule.ResourceNames, rule.Verbs) != "[serviceaccounts/token] [fjord-host-stats] [create]" {
					t.Errorf("%s: %+v", name, rule)
				}
			}
		}
	}
	if !found {
		t.Error("the API gets no token")
	}
	if strings.Contains(string(raw), "serviceAccountName: "+hostStatsAccount) {
		t.Error("something runs as it")
	}
}

// Fjord Cloud's own volumes tell of the storages they are in, also while no VM is on.
func TestHostUsageOfStorages(t *testing.T) {
	volume := func(namespace, name string, free, all int64) string {
		return fmt.Sprintf(`{"podRef":{"name":"p","namespace":"x"},"volume":[{"name":"v","availableBytes":%d,"capacityBytes":%d,"pvcRef":{"name":%q,"namespace":%q}}]}`, free, all, name, namespace)
	}
	var pods string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"node":{"memory":{"workingSetBytes":1}},"pods":[%s]}`, pods)
	}))
	defer server.Close()
	own := func(name, class string) *unstructured.Unstructured {
		c := claim(name, class)
		c.SetNamespace("fjord-system")
		return c
	}
	given := own("given", "fast") // 2 GiB were asked for
	_ = unstructured.SetNestedField(given.Object, "1000G", "status", "capacity", "storage")
	vm := volume("fjord-vms", "web", 300e9, 1000e9)
	backup, small := volume("fjord-system", "backup", 400e9, 1000e9), volume("fjord-system", "backup", gib, 2*gib)
	db := volume("fjord-system", "db", 100e9, 900e9)
	for _, test := range []struct {
		name, pods, claims      string
		backupClass, databaseIn string
		want                    string
		unread                  bool
	}{
		{"no vm", backup, "fjord-system/backup", "fast", "fast", "fast=600", false},
		{"our own before a vm's disk", vm + "," + backup, "fjord-system/backup", "fast", "fast", "fast=600", false},
		{"the first before the second", db + "," + backup, "fjord-system/backup,fjord-system/db", "fast", "fast", "fast=600", false},
		{"the second alone", db, "fjord-system/backup, fjord-system/db", "fast", "fast", "fast=800", false},
		{"not mounted", vm, "fjord-system/backup", "fast", "fast", "fast=700", false},
		{"three storages", vm + "," + backup + "," + db, "fjord-system/backup,fjord-system/db", "slow", "ssd", "fast=700 slow=600 ssd=800", false},
		{"a volume of its own", small, "fjord-system/backup", "fast", "fast", "", false},
		{"given more than asked for", volume("fjord-system", "given", 300e9, 1000e9), "fjord-system/given", "fast", "fast", "", false},
		{"one is not there", backup + "," + vm, "fjord-system/other,fjord-system/db", "fast", "fast", "fast=700", true},
		{"none is named", backup, "", "fast", "fast", "", false},
	} {
		var tokens atomic.Int32
		pods = test.pods
		reader := hostUsageReader(t, server, true, false, &tokens, usedNode("n1", "127.0.0.1"), claim("web", "fast"), own("backup", test.backupClass), own("db", test.databaseIn), given)
		var err error
		if reader.storages, err = NewStorages(reader.status, test.claims); err != nil {
			t.Fatal(err)
		}
		_, storages, unread, err := reader.HostUsage(context.Background())
		if err != nil || (unread["storage"] != nil) != test.unread {
			t.Errorf("%s: %v %v", test.name, unread, err)
		}
		var got []string
		for _, s := range storages {
			got = append(got, fmt.Sprintf("%s=%d", s.Storage, s.UsedBytes/1e9))
		}
		if strings.Join(got, " ") != test.want {
			t.Errorf("%s: %v, want %s", test.name, got, test.want)
		}
	}
}
