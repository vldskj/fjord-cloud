package readonly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func enabled(t *testing.T, loops ...string) *bytes.Buffer {
	Enable(loops...)
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() {
		Disable()
		log.SetOutput(os.Stderr)
	})
	return &out
}

func wantLines(t *testing.T, out *bytes.Buffer, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if n := strings.Count(out.String(), want); n != 1 {
			t.Errorf("%q is logged %d times:\n%s", want, n, out)
		}
	}
}

// Nothing but reads reaches the cluster, and whoever writes goes on as if it had.
func TestWritesStopAtTheClient(t *testing.T) {
	out := enabled(t)
	objects := map[string]string{
		"/apis/kubeovn.io/v1/security-groups":     `{"kind":"SecurityGroupList","apiVersion":"kubeovn.io/v1","metadata":{},"items":[{"kind":"SecurityGroup","apiVersion":"kubeovn.io/v1","metadata":{"name":"web"}},{"kind":"SecurityGroup","apiVersion":"kubeovn.io/v1","metadata":{"name":"other"}}]}`,
		"/apis/kubeovn.io/v1/security-groups/web": `{"kind":"SecurityGroup","apiVersion":"kubeovn.io/v1","metadata":{"name":"web","resourceVersion":"7","labels":{"fjord-cloud.io/project":"p1"},"annotations":{"other":"x","gone":"y"}},"spec":{"ingressRules":[]}}`,
		"/api/v1/namespaces/vms/secrets/login":    `{"kind":"Secret","apiVersion":"v1","metadata":{"name":"login"},"data":{"password":"b2xk"}}`,
		"/apis/apps/v1/namespaces/vms/deployments/lb": `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"lb","annotations":{"deployment.kubernetes.io/revision":"1"}},
			"spec":{"replicas":1,"revisionHistoryLimit":10,"template":{"spec":{"containers":[{"name":"a","image":"x","terminationMessagePath":"/dev"}]}}}}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s reached the cluster", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		if body := objects[r.URL.Path]; body != "" {
			fmt.Fprint(w, body)
			return
		}
		w.WriteHeader(404)
		_ = json.NewEncoder(w).Encode(apierrors.NewNotFound(schema.GroupResource{}, "x").Status())
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(Wrap(&rest.Config{Host: server.URL}, false))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	groups := client.Resource(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "security-groups"})
	get := func(name string) *unstructured.Unstructured {
		t.Helper()
		object, err := groups.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return object
	}

	same := get("web")
	if _, err := groups.Update(ctx, same, metav1.UpdateOptions{}); err != nil || out.Len() > 0 {
		t.Fatalf("writing the same: %v\n%s", err, out)
	}
	for range 2 {
		if _, err := groups.Patch(ctx, "web", types.MergePatchType, []byte(`{"spec":{"ingressRules":[{"port":22}]}}`), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if rules, _, _ := unstructured.NestedSlice(get("web").Object, "spec", "ingressRules"); len(rules) != 1 {
		t.Errorf("the change is not there: %v", rules)
	}
	wantLines(t, out, `would change SecurityGroup web (project=p1): spec.ingressRules: [] -> [{"port":22}]`)
	if _, err := groups.Patch(ctx, "web", types.MergePatchType, []byte(`{"metadata":{"annotations":{"gone":null}}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "metadata.annotations.gone")

	made := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubeovn.io/v1", "kind": "SecurityGroup", "metadata": map[string]any{"name": "new"}}}
	if _, err := groups.Create(ctx, same, metav1.CreateOptions{}); !apierrors.IsAlreadyExists(err) {
		t.Errorf("creating what there is: %v", err)
	}
	if made, err := groups.Create(ctx, made, metav1.CreateOptions{}); err != nil || made.GetUID() == "" {
		t.Errorf("%v %v", made, err)
	}
	get("new")
	names := func(selector string) string {
		t.Helper()
		list, err := groups.List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, item := range list.Items {
			names = append(names, item.GetName())
		}
		return strings.Join(names, " ")
	}
	if got := names("") + "|" + names("fjord-cloud.io/project=p1"); got != "other new web|other web" {
		t.Errorf("listed %q", got)
	}
	defer func() {
		if got := names(""); got != "other" {
			t.Errorf("listed %q in the end", got)
		}
	}()
	for _, name := range []string{"web", "new"} {
		if err := groups.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error(err)
		}
		if _, err := groups.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s after its deletion: %v", name, err)
		}
	}
	if err := groups.Delete(ctx, "never", metav1.DeleteOptions{}); !apierrors.IsNotFound(err) {
		t.Error(err)
	}
	if err := groups.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "a=b"}); err != nil {
		t.Error(err)
	}
	wantLines(t, out, "would create SecurityGroup new", "would delete SecurityGroup web", "would delete SecurityGroup new", `would delete every security-groups`)

	// What the cluster filled in is no change, and values that may be secret are not told.
	deployments := client.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("vms")
	deployment := func(image string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "lb", "namespace": "vms"},
			"spec": map[string]any{"replicas": int64(1), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "a", "image": image}}}}}}}
	}
	if _, err := deployments.Update(ctx, deployment("x"), metav1.UpdateOptions{}); err != nil || strings.Contains(out.String(), "Deployment") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := deployments.Update(ctx, deployment("y"), metav1.UpdateOptions{}); err != nil {
		t.Error(err)
	}
	wantLines(t, out, "would change Deployment lb: spec.template.spec.containers[0].image\n")
	secrets := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace("vms")
	if _, err := secrets.Patch(ctx, "login", types.MergePatchType, []byte(`{"data":{"password":"bmV3"}}`), metav1.PatchOptions{}); err != nil {
		t.Error(err)
	}
	wantLines(t, out, "would change Secret login: data.password\n")
}

func TestWhatMayOnlyBeListedIsStillCompared(t *testing.T) {
	out := enabled(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("%s %s reached the cluster", r.Method, r.URL)
		case r.URL.Path == "/api/v1/namespaces/vms/pods" && r.URL.Query().Get("fieldSelector") == "metadata.name=dns":
			fmt.Fprint(w, `{"kind":"PodList","apiVersion":"v1","metadata":{},"items":[{"metadata":{"name":"dns","namespace":"vms","annotations":{"config":"old"}}}]}`)
		case r.URL.Path == "/api/v1/namespaces/vms/pods":
			fmt.Fprint(w, `{"kind":"PodList","apiVersion":"v1","metadata":{},"items":[]}`)
		case strings.HasSuffix(r.URL.Path, "/configmaps/slow"):
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(apierrors.NewInternalError(errors.New("slow")).Status())
		case r.URL.Path == "/api/v1/namespaces/vms/services":
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(apierrors.NewInternalError(errors.New("slow")).Status())
		case strings.Contains(r.URL.Path, "/configmaps"):
			t.Errorf("%s was asked for after an error that is no refusal", r.URL)
		default:
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "x", errors.New("no get")).Status())
		}
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(Wrap(&rest.Config{Host: server.URL}, false))
	if err != nil {
		t.Fatal(err)
	}
	patch := func(resource, name, config string) (*unstructured.Unstructured, error) {
		return client.Resource(schema.GroupVersionResource{Version: "v1", Resource: resource}).Namespace("vms").Patch(context.Background(), name,
			types.MergePatchType, []byte(`{"metadata":{"annotations":{"config":"`+config+`"}}}`), metav1.PatchOptions{})
	}
	if _, err := patch("pods", "dns", "old"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "would") {
		t.Errorf("a patch that changes nothing is in the list:\n%s", out)
	}
	if pod, err := patch("pods", "dns", "new"); err != nil || pod.GetKind() != "Pod" || pod.GetAnnotations()["config"] != "new" {
		t.Errorf("patched: %v %v", pod, err)
	}
	wantLines(t, out, "would change Pod dns: metadata.annotations.config")
	if _, err := patch("pods", "gone", "new"); !apierrors.IsNotFound(err) {
		t.Errorf("a pod that is not there: %v", err)
	}
	if _, err := patch("secrets", "hidden", "new"); !apierrors.IsForbidden(err) {
		t.Errorf("what may not be listed either: %v", err)
	}
	if _, err := patch("configmaps", "slow", "new"); !apierrors.IsInternalError(err) {
		t.Errorf("a cluster that fails: %v", err)
	}
	if _, err := patch("services", "slow", "new"); !apierrors.IsInternalError(err) {
		t.Errorf("a list that fails: %v", err)
	}
	service := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "slow"}}}
	if _, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "services"}).Namespace("vms").Create(context.Background(), service, metav1.CreateOptions{}); !apierrors.IsInternalError(err) {
		t.Errorf("making what a failing cluster may have: %v", err)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "first-boot"}, "stringData": map[string]any{"userdata": "hunter2"}, "data": map[string]any{"token": "aHVudGVyMg=="}}}
	if _, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace("vms").Create(context.Background(), secret, metav1.CreateOptions{}); err != nil {
		t.Errorf("making what may not be read: %v", err)
	}
	wantLines(t, out, "would create Secret first-boot, unless there is one, which the API may not see")
	group := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubeovn.io/v1", "kind": "SecurityGroup", "metadata": map[string]any{"name": "web"}}}
	if _, err := client.Resource(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "security-groups"}).Create(context.Background(), group, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
		t.Errorf("making something else that may not be read: %v", err)
	}
	if strings.Contains(out.String(), "would create SecurityGroup") {
		t.Errorf("what may be there already is in the list as new:\n%s", out)
	}
	if strings.Contains(out.String(), "hunter2") || strings.Contains(out.String(), "aHVudGVyMg") {
		t.Error("the list has what is in a Secret")
	}
}

func TestTheListIsCompleteOnceEveryLoopLooked(t *testing.T) {
	out := enabled(t, "a", "b")
	Summarize()
	wantLines(t, out, "NOT complete: a has not looked yet | b has not looked yet")
	Failures("a", map[string]error{"vm 1": errors.New("timeout")})
	Round("b", nil)
	Summarize()
	wantLines(t, out, "NOT complete: a: vm 1: timeout\n")
	Failures("a", nil)
	Summarize()
	Summarize()
	wantLines(t, out, "the list is complete: would create 0, change 0, delete 0, call 0\n")
	gone := apierrors.NewNotFound(schema.GroupResource{Group: "kubeovn.io", Resource: "subnets"}, "a")
	Failures("a", map[string]error{"lb 1": fmt.Errorf("apply: %w", gone), "lb 2": Impossible(errors.New("full"))})
	Summarize()
	wantLines(t, out, "the list is complete: would create 0, change 0, delete 0, call 0 || cannot be done: a: lb 1: apply: "+gone.Error()+" | a: lb 2: full\n")
	noSuchKind := apierrors.NewGenericServerResponse(404, "get", schema.GroupResource{Resource: "subnets"}, "a", "404 page not found", 0, true)
	for _, err := range []error{noSuchKind, errors.Join(gone, errors.New("timeout")), fmt.Errorf("a: %w", errors.Join(gone, errors.New("timeout")))} {
		Round("a", err)
		Summarize()
		if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); !strings.Contains(lines[len(lines)-1], "NOT complete: a: ") {
			t.Errorf("%v: %s", err, lines[len(lines)-1])
		}
	}
}

// What no round comes back to stays on the list, whatever later rounds say.
func TestWhatWasMissedStaysOnTheList(t *testing.T) {
	out := enabled(t, "a")
	Missed("give back 10.0.0.9", errors.New("timeout"))
	Missed("give back 10.0.0.8", nil)
	Missed("delete image-a", Impossible(errors.New("not a cache")))
	Round("a", nil)
	Summarize()
	wantLines(t, out, "NOT complete: give back 10.0.0.9: timeout; it is not tried again until the API starts anew || cannot be done: delete image-a: not a cache\n")
}

// A user can break their own cluster, which must not keep the database from being restored.
func TestAUsersBrokenClusterIsNotUnseen(t *testing.T) {
	enabled(t, "a")
	var urls []string
	for _, code := range []int{400, 401, 403, 429, 500, 503} {
		answers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		defer answers.Close()
		urls = append(urls, answers.URL)
	}
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"kind":`))
	}))
	defer cut.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer silent.Close()
	dead := httptest.NewServer(nil)
	dead.Close()
	for _, url := range append(urls, cut.URL, silent.URL, dead.URL) {
		for _, tenant := range []bool{true, false} {
			client, err := dynamic.NewForConfig(Wrap(&rest.Config{Host: url, Timeout: time.Second}, tenant))
			if err != nil {
				t.Fatal(err)
			}
			nodes := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"})
			_, get := nodes.Get(context.Background(), "n", metav1.GetOptions{})
			_, list := nodes.List(context.Background(), metav1.ListOptions{})
			remove := nodes.Delete(context.Background(), "n", metav1.DeleteOptions{})
			for _, err := range []error{get, list, remove} {
				if err == nil || isImpossible(err) != tenant {
					t.Errorf("%s, a user's %v: %v", url, tenant, err)
				}
			}
		}
	}
}

func TestOffLeavesTheClientAlone(t *testing.T) {
	cfg := &rest.Config{}
	if Wrap(cfg, false); cfg.WrapTransport != nil || On() {
		t.Error("the client is changed although the mode is off")
	}
	Round("a", errors.New("no"))
	Failures("a", nil)
	Summarize()
}

// A loop that does not reach the cluster while the mode is on still puts what it would do in the list, once each.
func TestWouldIsListed(t *testing.T) {
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	Would("create", "a Job for %s", "x")
	if out.Len() != 0 {
		t.Fatalf("logged while off: %q", out.String())
	}
	Enable()
	defer Disable()
	Would("create", "a Job for %s", "x")
	Would("create", "a Job for %s", "x")
	Summarize()
	if strings.Count(out.String(), "would create a Job for x") != 1 || !strings.Contains(out.String(), "would create 1,") {
		t.Fatalf("%q", out.String())
	}
}
