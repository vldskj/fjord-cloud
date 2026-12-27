package kubevirt

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kubetesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

func storageIsUp(t *testing.T, c *ControlPlanes, id string) {
	t.Helper()
	sets := c.client.Resource(statefulSets).Namespace(c.namespace)
	set, err := sets.Get(context.Background(), etcdName(id), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(set.Object, int64(1), "status", "readyReplicas")
	if _, err := sets.Update(context.Background(), set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// The certificates must stay as they are: etcd and the API server have them already.
func TestControlPlaneStorageIsMadeOnce(t *testing.T) {
	ctx := context.Background()
	c := testControlPlanes()
	cp := domain.KubernetesControlPlane{ID: "k8s-1", ProjectID: "platform"}
	read := func() string {
		if _, err := c.applyStorage(ctx, cp); err != nil {
			t.Fatal(err)
		}
		secret, err := c.client.Resource(secrets).Namespace(c.namespace).Get(ctx, "k8s-1-etcd", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		key, _, _ := unstructured.NestedString(secret.Object, "data", "ca.key")
		return key
	}
	if first := read(); first == "" || read() != first {
		t.Error("the CA changed")
	}
	set := c.buildEtcd(cp)
	volumes, _, _ := unstructured.NestedSlice(set, "spec", "template", "spec", "volumes")
	if text := fmt.Sprint(volumes); strings.Contains(text, "ca.key") || !strings.Contains(text, "tls.key") {
		t.Errorf("the pod gets %s", text)
	}
}

// An etcd that cannot start any more must not keep a deleted cluster for ever.
func TestDeadStorageOfADeletedClusterIsReplaced(t *testing.T) {
	ctx := context.Background()
	c := testControlPlanes()
	cp := domain.KubernetesControlPlane{ID: "k8s-1", ProjectID: "platform", Version: "v1.36.0", PrivateIP: "10.0.0.9", Replicas: 1}
	if _, err := c.applyStorage(ctx, cp); err != nil {
		t.Fatal(err)
	}
	sets := c.client.Resource(statefulSets).Namespace(c.namespace)
	made := func(at time.Time) {
		set, err := sets.Get(ctx, "k8s-1-etcd", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set.SetCreationTimestamp(metav1.NewTime(at))
		if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	made(time.Now().Add(-time.Hour))
	there := func() bool { _, err := sets.Get(ctx, "k8s-1-etcd", metav1.GetOptions{}); return err == nil }
	plane := &unstructured.Unstructured{Object: buildTenantControlPlane(c.namespace, cp)}
	planes := c.resources()
	if _, err := planes.Create(ctx, plane, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deleting := func(since time.Duration, store string) {
		at := metav1.NewTime(time.Now().Add(-since))
		plane.SetDeletionTimestamp(&at)
		_ = unstructured.SetNestedField(plane.Object, store, "spec", "dataStore")
		if _, err := planes.Update(ctx, plane, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	step := func() {
		t.Helper()
		if err := c.replaceDeadStorage(ctx, cp.ID); err != nil {
			t.Fatal(err)
		}
	}
	if step(); !there() {
		t.Fatal("the storage of a cluster that stays is gone")
	}
	deleting(time.Minute, "k8s-1")
	if step(); !there() {
		t.Fatal("Kamaji got no time")
	}
	deleting(time.Hour/2, "default")
	if step(); !there() {
		t.Fatal("touched though the cluster is in the shared one")
	}
	deleting(time.Hour/2, "k8s-1")
	if step(); there() {
		t.Fatal("the dead storage is still there")
	}
	if step(); there() {
		t.Fatal("made again while the old one's secret is there")
	}
	for _, gvr := range []schema.GroupVersionResource{secrets, k8sServices} { // Kubernetes does this
		if err := c.client.Resource(gvr).Namespace(c.namespace).Delete(ctx, "k8s-1-etcd", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	refuse := true
	c.client.(*fake.FakeDynamicClient).PrependReactor("create", "secrets", func(kubetesting.Action) (bool, runtime.Object, error) {
		return refuse, nil, errors.New("not now")
	})
	if err := c.replaceDeadStorage(ctx, cp.ID); err == nil || !there() {
		t.Fatalf("a new storage without its certificates: %v", err)
	}
	made(time.Now())
	refuse = false
	step()
	for _, gvr := range []schema.GroupVersionResource{secrets, k8sServices} {
		if _, err := c.client.Resource(gvr).Namespace(c.namespace).Get(ctx, "k8s-1-etcd", metav1.GetOptions{}); err != nil {
			t.Fatalf("the rest of the new storage is not made later: %v", err)
		}
	}
	if step(); !there() {
		t.Fatal("the new storage is replaced again")
	}
	if _, err := c.client.Resource(dataStores).Get(ctx, "k8s-1", metav1.GetOptions{}); err != nil {
		t.Errorf("Kamaji lost its data store: %v", err)
	}
	backup := func() error {
		_, err := c.client.Resource(cronJobs).Namespace(c.namespace).Get(ctx, "k8s-1-etcd-backup", metav1.GetOptions{})
		return err
	}
	if err := backup(); err != nil {
		t.Errorf("the backups went with the dead storage: %v", err)
	}
	if _, err := c.deleteStorage(ctx, "k8s-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.client.Resource(k8sClaims).Namespace(c.namespace).Get(ctx, "k8s-1-etcd-backup", metav1.GetOptions{}); err == nil || backup() == nil {
		t.Error("the backups of a deleted cluster stay")
	}
}

func TestStorageThatDoesNotStartIsAFailure(t *testing.T) {
	ctx := context.Background()
	c := testControlPlanes()
	cp := domain.KubernetesControlPlane{ID: "k8s-1", Version: "v1.36.0", PrivateIP: "10.0.0.9"}
	if err := c.Apply(ctx, cp); !errors.Is(err, ErrControlPlaneStorageStarting) {
		t.Fatal(err)
	}
	sets := c.client.Resource(statefulSets).Namespace(c.namespace)
	set, err := sets.Get(ctx, "k8s-1-etcd", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	set.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-time.Hour)))
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, cp); !errors.Is(err, ErrControlPlaneRefused) {
		t.Errorf("after an hour: %v", err)
	}
}

// The console shows the limit.
func TestScreenKnowsTheStorageLimit(t *testing.T) {
	page, err := os.ReadFile("../../../frontend/src/pages/KubernetesDetail.tsx")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("const STORAGE_MIB = %d;", etcdQuota>>20); !strings.Contains(string(page), want) {
		t.Errorf("the console does not say %q", want)
	}
}

func TestKeepEtcd(t *testing.T) {
	const quota, mib = int64(100 << 20), int64(1 << 20)
	for _, c := range []struct {
		name        string
		size, inUse int64 // MiB
		alarm       bool
		want        string
		calls       []string
	}{
		{"mostly empty", 5, 4, false, "", nil},
		{"nearly full", 85, 82, false, "HIGH", nil},
		{"full", 100, 99, true, "FULL", nil},
		{"full, and users made room", 100, 40, true, "", []string{"defragment", "disarm"}},
		{"full, and a little room", 100, 85, true, "HIGH", []string{"defragment", "disarm"}},
		{"defragmented by someone else", 40, 40, true, "", []string{"disarm"}},
		{"much freed room", 50, 10, false, "", []string{"defragment"}},
	} {
		var calls []string
		size := c.size
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			out := map[string]any{}
			switch what := filepath.Base(r.URL.Path); {
			case what == "status":
				out = map[string]any{"header": map[string]any{"member_id": "42"}, "dbSize": fmt.Sprint(size * mib), "dbSizeInUse": fmt.Sprint(c.inUse * mib), "dbSizeQuota": fmt.Sprint(quota)}
			case what == "defragment":
				size = c.inUse
				calls = append(calls, what)
			case strings.Contains(string(body), "DEACTIVATE"):
				if !strings.Contains(string(body), `"memberID":"42"`) {
					t.Errorf("%s: disarms %s", c.name, body)
				}
				calls = append(calls, "disarm")
			case c.alarm:
				out["alarms"] = []any{map[string]any{"memberID": "42", "alarm": "NOSPACE"}}
			}
			_ = json.NewEncoder(w).Encode(out)
		}))
		got, err := keepEtcd(context.Background(), server.Client(), server.URL)
		server.Close()
		if err != nil || got != c.want || !slices.Equal(calls, c.calls) {
			t.Errorf("%s: %q, %v, calls %v; want %q, %v", c.name, got, err, calls, c.want, c.calls)
		}
	}
}

func decode(value any) []byte {
	decoded, _ := base64.StdEncoding.DecodeString(value.(string))
	return decoded
}

// etcd is not asked through a client that stops changes, so it must not be asked for any.
func TestKeepEtcdReadOnly(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, filepath.Base(r.URL.Path)+string(body))
		_ = json.NewEncoder(w).Encode(map[string]any{"dbSize": "100", "dbSizeInUse": "40", "dbSizeQuota": "100",
			"alarms": []any{map[string]any{"memberID": "42", "alarm": "NOSPACE"}}})
	}))
	defer server.Close()
	readonly.Enable()
	defer readonly.Disable()
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	_, err := keepEtcd(context.Background(), server.Client(), server.URL)
	if err != nil || !slices.Equal(calls, []string{"status{}", "alarm{}"}) {
		t.Errorf("%v, calls %v", err, calls)
	}
	for _, want := range []string{"would call defragment of " + server.URL, "would call end of the alarm of " + server.URL} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("not said: %s\n%s", want, &out)
		}
	}
}

// An etcd that does not answer is told of, and does not keep the list from being complete.
func TestBrokenStorageLeavesTheListComplete(t *testing.T) {
	c := testControlPlanes()
	if _, err := c.applyStorage(t.Context(), domain.KubernetesControlPlane{ID: "k8s-1", ProjectID: "platform"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // before it is asked, so that nothing goes out
	readonly.Enable("kubernetes sync")
	defer readonly.Disable()
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	_, err := c.KeepStorage(ctx, "k8s-1")
	if err == nil {
		t.Fatal("no error")
	}
	readonly.Round("kubernetes sync", fmt.Errorf("storage: %w", err))
	readonly.Summarize()
	if got := out.String(); !strings.Contains(got, "the list is complete") || !strings.Contains(got, "etcd status") {
		t.Errorf("%s", got)
	}
}

// TestKeepEtcdForReal fills an etcd that runs with our own command line and certificates, and brings it back. It needs
// FJORD_ETCD_TEST_RUNTIME, a program such as podman that runs containers.
func TestKeepEtcdForReal(t *testing.T) {
	runtime := os.Getenv("FJORD_ETCD_TEST_RUNTIME")
	if runtime == "" {
		t.Skip("FJORD_ETCD_TEST_RUNTIME is not set")
	}
	const image, name = config.DefaultEtcdImage, "fjord-etcd-test"
	c := &ControlPlanes{namespace: "fjord-kubernetes", etcdImage: image}
	cp := domain.KubernetesControlPlane{ID: "k8s-1"}
	data, err := newEtcdCertificates(c.etcdHost(cp.ID), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, file := range []string{"ca.crt", "tls.crt", "tls.key"} {
		content, _ := base64.StdEncoding.DecodeString(data[file].(string))
		if err := os.WriteFile(filepath.Join(dir, file), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	containers, _, _ := unstructured.NestedSlice(c.buildEtcd(cp), "spec", "template", "spec", "containers")
	args := []string{"run", "-d", "--rm", "--name", name, "--read-only", "--cap-drop=ALL", "--tmpfs", "/var/run/etcd:mode=0755", "-p", "127.0.0.1::2379", "-v", dir + ":/pki:ro", image}
	for _, a := range containers[0].(map[string]any)["command"].([]any) {
		if arg := a.(string); strings.HasPrefix(arg, "--quota") {
			args = append(args, "--quota-backend-bytes=16777216")
		} else {
			args = append(args, arg)
		}
	}
	run := func(args ...string) string {
		out, err := exec.Command(runtime, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(args...)
	t.Cleanup(func() { _ = exec.Command(runtime, "rm", "-f", name).Run() })
	address := run("port", name, "2379")
	url := "https://localhost:" + address[strings.LastIndex(address, ":")+1:]
	client, err := etcdClient(&unstructured.Unstructured{Object: map[string]any{"data": data}})
	if err != nil {
		t.Fatal(err)
	}
	keep := func() string {
		t.Helper()
		var got string
		var err error
		for range 30 {
			if got, err = keepEtcd(context.Background(), client, url); err == nil {
				return got
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal(err)
		return ""
	}
	if got := keep(); got != "" {
		t.Errorf("empty: %q", got)
	}
	if response, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: client.Transport.(*http.Transport).TLSClientConfig.Clone()}}).Post(url+"/v3/kv/range", "application/json", strings.NewReader(`{"key":"YQ=="}`)); err != nil || response.StatusCode != 200 {
		t.Errorf("with a certificate: %v", err)
	}
	bare := client.Transport.(*http.Transport).TLSClientConfig.Clone()
	bare.Certificates = nil
	if _, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: bare}}).Post(url+"/v3/kv/range", "application/json", strings.NewReader(`{"key":"YQ=="}`)); err == nil {
		t.Error("etcd lets in who has no certificate")
	}
	other, err := newEtcdCertificates(c.etcdHost(cp.ID), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := tls.X509KeyPair(decode(other["tls.crt"]), decode(other["tls.key"]))
	if err != nil {
		t.Fatal(err)
	}
	bare = bare.Clone()
	bare.Certificates = []tls.Certificate{stranger}
	if _, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: bare}}).Post(url+"/v3/kv/range", "application/json", strings.NewReader(`{"key":"YQ=="}`)); err == nil {
		t.Error("etcd lets in who has another cluster's certificate")
	}
	post := func(path, body string) (int, string) {
		response, err := client.Post(url+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		answer, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(answer)
	}
	value := base64.StdEncoding.EncodeToString(make([]byte, 900000))
	put := func(i int) int {
		key := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("/t/%02d", i)))
		status, _ := post("/v3/kv/put", `{"key":"`+key+`","value":"`+value+`"}`)
		return status
	}
	// The file can be full while much of it is free. Such an etcd comes back at once, so this goes on until it does not.
	n, got := 0, ""
	for n < 40 && got != domain.KubernetesStorageFull {
		if put(n) == http.StatusOK {
			n++
		} else {
			got = keep()
		}
	}
	if got != domain.KubernetesStorageFull || put(n) == http.StatusOK {
		t.Fatalf("after %d writes: %q", n, got)
	}
	from, to := base64.StdEncoding.EncodeToString([]byte("/t/")), base64.StdEncoding.EncodeToString([]byte("/t0"))
	_, answer := post("/v3/kv/deleterange", `{"key":"`+from+`","range_end":"`+to+`"}`)
	var deleted struct {
		Header struct {
			Revision string `json:"revision"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(answer), &deleted); err != nil {
		t.Fatal(err)
	}
	if status, answer := post("/v3/kv/compaction", `{"revision":"`+deleted.Header.Revision+`","physical":true}`); status != 200 { // etcd does this every five minutes
		t.Fatal(answer)
	}
	if got := keep(); got != "" || put(0) != http.StatusOK {
		t.Errorf("does not take writes after there is room: %q", got)
	}
}
