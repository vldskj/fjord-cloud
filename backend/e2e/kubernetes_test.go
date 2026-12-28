//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const kubernetesNamespace = "fjord-kubernetes"

var gvrControlPlane = schema.GroupVersionResource{Group: "kamaji.clastix.io", Version: "v1alpha1", Resource: "tenantcontrolplanes"}

var (
	gvrDataStore   = schema.GroupVersionResource{Group: "kamaji.clastix.io", Version: "v1alpha1", Resource: "datastores"}
	gvrCronJob     = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}
	gvrStatefulSet = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
)

type kubernetesView struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Message        string `json:"message"`
	Version        string `json:"version"`
	RunningVersion string `json:"runningVersion"`
	PrivateIP      string `json:"privateIp"`
	WorkerCount    int    `json:"workerCount"`
	Storage        string `json:"storage"`
	Workers        []struct {
		ID      string `json:"id"`
		Version string `json:"version"`
		Status  string `json:"status"`
	} `json:"workers"`
}

// settled reports whether a cluster has exactly count workers, all ready and of its version.
func (k kubernetesView) settled(count int) bool {
	for _, w := range k.Workers {
		if w.Status != "Ready" || w.Version != k.Version {
			return false
		}
	}
	return k.Status == "Running" && len(k.Workers) == count
}

// kubernetesTraces names what our cluster holds of a user's cluster.
func (c lbCluster) kubernetesTraces(t *testing.T, id string) []string {
	t.Helper()
	ctx, found := context.Background(), []string{}
	for _, o := range []struct {
		namespace string
		gvr       schema.GroupVersionResource
	}{
		{"", gvrDataStore}, {kubernetesNamespace, gvrStatefulSet}, {kubernetesNamespace, gvrCronJob}, {kubernetesNamespace, gvrPVC}, {kubernetesNamespace, gvrControlPlane}, {kubernetesNamespace, gvrDeployment}, {vmNamespace, gvrDeployment}, {vmNamespace, gvrConfigMap},
		{vmNamespace, gvrVM}, {vmNamespace, gvrVMI}, {vmNamespace, gvrDV},
	} {
		list, err := c.kube.Resource(o.gvr).Namespace(o.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list %s: %v", o.gvr.Resource, err)
		}
		for _, item := range list.Items {
			if strings.Contains(item.GetName(), id) {
				found = append(found, o.gvr.Resource+"/"+item.GetName())
			}
		}
	}
	for _, namespace := range []string{kubernetesNamespace, vmNamespace} {
		held, err := c.core.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list secrets: %v", err)
		}
		for _, secret := range held.Items {
			if strings.Contains(secret.Name, id) {
				found = append(found, "secret/"+secret.Name)
			}
		}
		claims, err := c.core.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list volume claims: %v", err)
		}
		for _, claim := range claims.Items {
			if strings.Contains(claim.Name, id) {
				found = append(found, "pvc/"+claim.Name)
			}
		}
	}
	// A volume whose claim is gone can stay, with the cluster's secrets in it.
	volumes, err := c.core.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list volumes: %v", err)
	}
	for _, volume := range volumes.Items {
		if claim := volume.Spec.ClaimRef; claim != nil && strings.Contains(claim.Name, id) {
			found = append(found, "pv/"+volume.Name+" of "+claim.Name)
		}
	}
	return found
}

// writeKubeconfig puts a kubeconfig into a container in pieces, as a terminal takes no long lines.
func writeKubeconfig(t *testing.T, shell interface {
	run(command string, timeout time.Duration) (int, string)
}, config []byte, file string) {
	t.Helper()
	shell.run("stty -echo; mkdir -p /root/.kube; rm -f /tmp/c", 10*time.Second) // so that a failing test does not print it
	for part := range slices.Chunk([]byte(base64.StdEncoding.EncodeToString(config)), 1000) {
		if rc, _ := shell.run("printf %s "+string(part)+" >> /tmp/c", 10*time.Second); rc != 0 {
			t.Fatal("could not write the kubeconfig")
		}
	}
	if rc, _ := shell.run("base64 -d /tmp/c > "+file+" && rm /tmp/c", 10*time.Second); rc != 0 {
		t.Fatal("could not write the kubeconfig")
	}
}

// TestKubernetes takes a user's cluster through its life: a first worker while the API restarts, kubectl from a
// container in the VPC, a second worker and traffic between the two, one worker less, an upgrade, and deletion.
// It has at most two worker VMs at a time and takes about 20 minutes.
func TestKubernetes(t *testing.T) {
	e := newEnv(t)
	var health struct {
		Kubernetes bool     `json:"kubernetes"`
		Versions   []string `json:"kubernetesVersions"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if !health.Kubernetes || len(health.Versions) < 2 {
		t.Skipf("the cluster offers no Kubernetes with two versions: %+v", health)
	}
	slices.Sort(health.Versions)
	first, next := health.Versions[0], health.Versions[1]

	const project, base = "platform", "/projects/platform"
	c := containers{newLBCluster(t, e), t, base}
	name := fmt.Sprintf("k8s%d", time.Now().Unix()%100000)
	var machine struct {
		Data struct{ ID string } `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/admin/machine-types", map[string]any{ // the smallest that a worker may have
		"name": name, "cpu": 2, "memoryBytes": 2 << 30, "rootDiskBytes": 20 << 30,
	}, http.StatusCreated, &machine)
	machineType := machine.Data.ID
	t.Cleanup(func() { e.tryDelete("/admin/machine-types/" + machineType) })
	octet := 200 + 2*rand.Intn(20)
	network := project + "-" + name
	subnet := network + "-a"
	clusters := base + "/kubernetes-clusters"
	t.Cleanup(func() { e.deleteNetwork(t, base+"/networks/"+network) })
	t.Cleanup(func() { e.deleteSubnets(t, base+"/networks/"+network+"/subnets") })
	t.Cleanup(func() { c.deleteAll(network) })
	e.mustCall(t, http.MethodPost, base+"/networks", map[string]any{
		"name": name, "cidr": fmt.Sprintf("10.%d.0.0/16", octet),
		"subnets": []map[string]string{
			{"name": "a", "cidr": fmt.Sprintf("10.%d.1.0/24", octet), "type": "public"},
			{"name": "p", "cidr": fmt.Sprintf("10.%d.2.0/24", octet), "type": "private"},
		},
	}, http.StatusCreated, nil)

	request := map[string]any{"name": name, "version": first, "subnetId": network + "-p", "machineTypeId": machineType, "workerCount": 1}
	if status := e.call(t, http.MethodPost, clusters, request, nil); status < 400 || status >= 500 {
		t.Errorf("a cluster in a private subnet: %d", status)
	}
	request["subnetId"] = subnet
	var made struct {
		Data kubernetesView `json:"data"`
	}
	e.mustCall(t, http.MethodPost, clusters, request, http.StatusCreated, &made)
	id, path := made.Data.ID, clusters+"/"+made.Data.ID
	t.Cleanup(func() { e.deleteUntilGoneIn(t, path, 10*time.Minute) })
	read := func() kubernetesView {
		var out struct {
			Data kubernetesView `json:"data"`
		}
		// While the API restarts there is no answer.
		_, _ = e.request(http.MethodGet, path, nil, &out)
		return out.Data
	}
	settle := func(what string, count, atMost int) kubernetesView {
		t.Helper()
		var now kubernetesView
		took := within(t, 15*time.Minute, what, func() (bool, string) {
			now = read()
			if len(now.Workers) > atMost {
				t.Fatalf("%s: %d workers at once: %+v", what, len(now.Workers), now)
			}
			return now.settled(count), fmt.Sprintf("%+v", now)
		})
		t.Logf("%s: %s", what, took)
		return now
	}

	within(t, 5*time.Minute, "the first worker's VM", func() (bool, string) {
		traces := c.kubernetesTraces(t, id)
		return slices.ContainsFunc(traces, func(s string) bool { return strings.HasPrefix(s, "virtualmachines/") }), fmt.Sprint(traces)
	})
	pods, err := c.core.CoreV1().Pods("fjord-system").List(context.Background(), metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=fjord-api"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("the API's pods: %v", err)
	}
	for _, pod := range pods.Items {
		if err := c.core.CoreV1().Pods("fjord-system").Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	now := settle("a cluster with one worker, the API restarted meanwhile", 1, 1)

	nobody := &env{api: e.api, session: &http.Cookie{Name: "fjord_session", Value: "made-up"}}
	nobody.mustCall(t, http.MethodPost, path+"/kubeconfig", nil, http.StatusUnauthorized, nil)
	e.mustCall(t, http.MethodPost, "/projects/data/kubernetes-clusters/"+id+"/kubeconfig", nil, http.StatusNotFound, nil)
	theirs := e.member(t, "e2e-k8s-member", "data")
	theirs.mustCall(t, http.MethodGet, path, nil, http.StatusNotFound, nil)
	theirs.mustCall(t, http.MethodPost, path+"/kubeconfig", nil, http.StatusNotFound, nil)
	theirs.mustCall(t, http.MethodDelete, path, nil, http.StatusNotFound, nil)

	// The way a user takes: the downloaded kubeconfig, used from within the VPC.
	box := c.wait(c.create(name, subnet, nil).ID, "Running")
	shell := c.shell(box.ID)
	run := func(what, command string, timeout time.Duration) string {
		t.Helper()
		rc, out := shell.run(command, timeout)
		if rc != 0 {
			t.Fatalf("%s: %d: %s", what, rc, out)
		}
		return out
	}
	run("get kubectl", "wget -qO /usr/local/bin/kubectl https://dl.k8s.io/release/"+first+"/bin/linux/amd64/kubectl && chmod +x /usr/local/bin/kubectl", 3*time.Minute)
	writeKubeconfig(t, shell, e.download(t, path+"/kubeconfig"), "/root/.kube/config")
	kubectl := func(what, args string) string {
		t.Helper()
		return run(what, "kubectl --request-timeout=30s "+args, 2*time.Minute)
	}
	kubectl("a pod and its service", "run web --image="+webImage+" --port=80 --expose && kubectl wait --for=condition=Ready pod/web --timeout=90s")
	if out := kubectl("exec", "exec web -- wget -T5 -qO- http://web.default.svc.cluster.local"); !strings.Contains(out, "nginx") {
		t.Errorf("a service by its name: %s", out)
	}
	if out := kubectl("logs", "logs web"); !strings.Contains(out, "GET / ") {
		t.Errorf("logs: %s", out)
	}
	// Each member has their own, and loses it with the project.
	leaver := e.member(t, "e2e-k8s-leaver", "platform")
	writeKubeconfig(t, shell, leaver.download(t, path+"/kubeconfig"), "/tmp/leaver")
	run("a member's own kubeconfig", "kubectl --kubeconfig /tmp/leaver --request-timeout=30s get secrets -A >/dev/null", time.Minute)
	e.mustCall(t, http.MethodDelete, "/admin/projects/platform/members/e2e-k8s-leaver", nil, http.StatusNoContent, nil)
	left := time.Now()
	within(t, time.Minute, "a member who left is shut out", func() (bool, string) {
		rc, out := shell.run("kubectl --kubeconfig /tmp/leaver --request-timeout=30s get secrets -A 2>&1 >/dev/null", time.Minute)
		return rc != 0 && (strings.Contains(out, "orbidden") || strings.Contains(out, "nauthorized")), fmt.Sprint(rc)
	})
	t.Logf("a member who left was shut out after %s", time.Since(left).Round(time.Second))
	kubectl("who stays", "get nodes")
	run("nobody is in the administrator's group", `test -z "$(kubectl get clusterrolebinding kubeadm:cluster-admins -o jsonpath='{.subjects}' | tr -d '[]')"`, time.Minute)

	run("the token of a joined worker is gone", `test "$(kubectl -n kube-system get secret -l fjord-cloud.io/worker-id -o name | wc -l)" = 0`, time.Minute)

	e.mustCall(t, http.MethodPut, path+"/worker-count", map[string]any{"workerCount": 2}, http.StatusAccepted, nil)
	now = settle("a second worker", 2, 2)
	kubectl("a pod on each worker", "create deployment pair --image="+webImage+" --replicas=2 --dry-run=client -o yaml | sed 's/^      containers:/      topologySpreadConstraints: [{maxSkew: 1, topologyKey: kubernetes.io\\/hostname, whenUnsatisfiable: DoNotSchedule, labelSelector: {matchLabels: {app: pair}}}]\\n      containers:/' | kubectl apply -f - && kubectl rollout status deployment/pair --timeout=90s")
	kubectl("from each of them to the other", `get pods -l app=pair -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP}{"\n"}{end}' > /tmp/p; for from in $(cut -d" " -f1 /tmp/p); do for to in $(cut -d" " -f2 /tmp/p); do kubectl exec $from -- wget -T5 -qO /dev/null http://$to || exit 1; done; done; test $(wc -l < /tmp/p) = 2`)

	e.mustCall(t, http.MethodPut, path+"/worker-count", map[string]any{"workerCount": 1}, http.StatusAccepted, nil)
	settle("one worker less", 1, 2)
	run("one node is left", `test "$(kubectl get nodes --no-headers | wc -l)" = 1`, time.Minute)

	e.mustCall(t, http.MethodPut, path+"/version", map[string]any{"version": next}, http.StatusAccepted, nil)
	now = settle("an upgrade", 1, 2)
	if now.RunningVersion != next {
		t.Errorf("runs %s, want %s", now.RunningVersion, next)
	}
	kubectl("the pods moved", "rollout status deployment/pair --timeout=10s; kubectl get nodes --no-headers | grep "+next)
	if status := e.call(t, http.MethodPut, path+"/version", map[string]any{"version": first}, nil); status < 400 || status >= 500 {
		t.Errorf("an older version: %d", status)
	}

	started := time.Now()
	if !e.deleteUntilGoneIn(t, path, 10*time.Minute) {
		return
	}
	t.Logf("deleted: %s", time.Since(started).Round(time.Second))
	within(t, 2*time.Minute, "nothing left of the cluster", func() (bool, string) {
		traces := append(c.kubernetesTraces(t, id), c.addressTraces(t, now.PrivateIP, subnet)...)
		return len(traces) == 0, fmt.Sprint(traces)
	})
}

// deleteUntilGoneIn deletes something that takes longer than other things to go.
func (e *env) deleteUntilGoneIn(t *testing.T, path string, timeout time.Duration) bool {
	t.Helper()
	state := ""
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		var gone bool
		if gone, state = e.tryDelete(path); gone {
			return true
		}
	}
	t.Errorf("%s is still there after %s: %s", path, timeout, state)
	return false
}

// download asks for a file, as for a kubeconfig, and returns it.
func (e *env) download(t *testing.T, path string) []byte {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, e.api+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(e.session)
	response, err := apiClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("download %s: %d %v", path, response.StatusCode, err)
	}
	return body
}

// member returns the session of a user who is only a member of a project.
func (e *env) member(t *testing.T, id, project string) *env {
	t.Helper()
	var made struct {
		Data struct{ TemporaryPassword string }
	}
	status := e.call(t, http.MethodPost, "/admin/users", map[string]any{"id": id, "displayName": id, "role": "user"}, &made)
	if status == http.StatusConflict {
		e.mustCall(t, http.MethodPatch, "/admin/users/"+id, map[string]any{"disabled": false}, http.StatusOK, nil)
		e.mustCall(t, http.MethodPost, "/admin/users/"+id+"/reset-password", nil, http.StatusOK, &made)
	} else if status != http.StatusCreated {
		t.Fatalf("create user: %d", status)
	}
	membership := "/admin/projects/" + project + "/members/" + id
	t.Cleanup(func() {
		e.tryDelete(membership)
		e.mustCall(t, http.MethodPatch, "/admin/users/"+id, map[string]any{"disabled": true}, http.StatusOK, nil)
	})
	e.mustCall(t, http.MethodPost, "/admin/projects/"+project+"/members", map[string]any{"userIds": []string{id}}, http.StatusNoContent, nil)
	session, err := e.login(id, made.Data.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	theirs := &env{api: e.api, kube: e.kube, session: session}
	theirs.mustCall(t, http.MethodPut, "/auth/password", map[string]string{"current": made.Data.TemporaryPassword, "new": fmt.Sprintf("e2e-%d", time.Now().UnixNano())}, http.StatusNoContent, nil)
	return theirs
}

// kubernetesLab makes user clusters without workers, which need no VM, in a VPC of their own.
type kubernetesLab struct {
	c                       containers
	e                       *env
	versions                []string
	name, network, clusters string
	machineType             string
	started                 time.Time
}

func newKubernetesLab(t *testing.T, prefix string) kubernetesLab {
	t.Helper()
	e := newEnv(t)
	var health struct {
		Versions []string `json:"kubernetesVersions"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if len(health.Versions) == 0 {
		t.Skip("the cluster offers no Kubernetes")
	}
	const project, base = "platform", "/projects/platform"
	c := containers{newLBCluster(t, e), t, base}
	name := fmt.Sprintf("%s%d", prefix, time.Now().Unix()%100000)
	var machine struct {
		Data struct{ ID string } `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/admin/machine-types", map[string]any{
		"name": name, "cpu": 2, "memoryBytes": 2 << 30, "rootDiskBytes": 20 << 30,
	}, http.StatusCreated, &machine)
	t.Cleanup(func() { e.tryDelete("/admin/machine-types/" + machine.Data.ID) })
	network, octet := project+"-"+name, 201+2*rand.Intn(20)
	t.Cleanup(func() { e.deleteNetwork(t, base+"/networks/"+network) })
	t.Cleanup(func() { e.deleteSubnets(t, base+"/networks/"+network+"/subnets") })
	t.Cleanup(func() { c.deleteAll(network) })
	e.mustCall(t, http.MethodPost, base+"/networks", map[string]any{
		"name": name, "cidr": fmt.Sprintf("10.%d.0.0/16", octet),
		"subnets": []map[string]string{{"name": "a", "cidr": fmt.Sprintf("10.%d.1.0/24", octet), "type": "public"}},
	}, http.StatusCreated, nil)
	return kubernetesLab{c, e, health.Versions, name, network, base + "/kubernetes-clusters", machine.Data.ID, time.Now()}
}

func (l kubernetesLab) read(id string) kubernetesView {
	var out struct {
		Data kubernetesView `json:"data"`
	}
	_, _ = l.e.request(http.MethodGet, l.clusters+"/"+id, nil, &out)
	return out.Data
}

// make returns the IDs of new clusters that run, by their names here.
func (l kubernetesLab) make(t *testing.T, names ...string) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, which := range names {
		var made struct {
			Data kubernetesView `json:"data"`
		}
		l.e.mustCall(t, http.MethodPost, l.clusters, map[string]any{
			"name": l.name + "-" + which, "version": l.versions[0], "subnetId": l.network + "-a", "machineTypeId": l.machineType, "workerCount": 0,
		}, http.StatusCreated, &made)
		ids[which] = made.Data.ID
		t.Cleanup(func() { l.delete(t, which, made.Data.ID) })
	}
	for which, id := range ids {
		within(t, 5*time.Minute, which+" to run", func() (bool, string) { k := l.read(id); return k.Status == "Running", fmt.Sprintf("%+v", k) })
		t.Logf("%s runs after %s", which, time.Since(l.started).Round(time.Second))
	}
	return ids
}

func (l kubernetesLab) delete(t *testing.T, which, id string) {
	t.Helper()
	if l.e.deleteUntilGoneIn(t, l.clusters+"/"+id, 10*time.Minute) {
		within(t, 2*time.Minute, "nothing left of "+which, func() (bool, string) {
			traces := l.c.kubernetesTraces(t, id)
			return len(traces) == 0, fmt.Sprint(traces)
		})
	}
}

// TestKubernetesDeadStorage deletes clusters whose etcd cannot be reached any more. Kamaji keeps a deleted control plane
// until it has cleaned up in there, so Fjord has to put an empty one in its place.
func TestKubernetesDeadStorage(t *testing.T) {
	l := newKubernetesLab(t, "dead")
	ids := l.make(t, "stopped", "lost")
	ctx := context.Background()
	sets := l.e.kube.Resource(gvrStatefulSet).Namespace(kubernetesNamespace)
	if _, err := sets.Patch(ctx, ids["stopped"]+"-etcd", types.MergePatchType, []byte(`{"spec":{"replicas":0}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	// Its volume, certificates and address go with it.
	if err := sets.Delete(ctx, ids["lost"]+"-etcd", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	pods := l.e.kube.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(kubernetesNamespace)
	for which, id := range ids {
		within(t, 3*time.Minute, which+" to be without etcd", func() (bool, string) {
			_, err := pods.Get(ctx, id+"-etcd-0", metav1.GetOptions{})
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
	}
	started := time.Now()
	for _, id := range ids {
		l.e.tryDelete(l.clusters + "/" + id)
	}
	time.Sleep(2 * time.Minute)
	for which, id := range ids {
		if l.read(id).ID == "" {
			t.Errorf("%s went before its etcd can have been replaced: this shows nothing", which)
		}
	}
	for which, id := range ids {
		l.delete(t, which, id)
		t.Logf("%s is gone %s after it was deleted", which, time.Since(started).Round(time.Second))
	}
}

// TestKubernetesStorageFull fills up one user cluster and looks at another meanwhile, and then makes room again.
func TestKubernetesStorageFull(t *testing.T) {
	l := newKubernetesLab(t, "full")
	c, e, name, network, clusters, read := l.c, l.e, l.name, l.network, l.clusters, l.read
	ids := l.make(t, "full", "other")

	shell := c.shell(c.wait(c.create(name, network+"-a", nil).ID, "Running").ID)
	run := func(what, command string, timeout time.Duration) string {
		t.Helper()
		rc, out := shell.run(command, timeout)
		if rc != 0 {
			t.Fatalf("%s: %d: %s", what, rc, out)
		}
		return out
	}
	run("get kubectl", "wget -qO /usr/local/bin/kubectl https://dl.k8s.io/release/"+l.versions[0]+"/bin/linux/amd64/kubectl && chmod +x /usr/local/bin/kubectl", 3*time.Minute)
	for which, id := range ids {
		writeKubeconfig(t, shell, e.download(t, clusters+"/"+id+"/kubeconfig"), "/tmp/"+which)
	}
	run("a namespace", "kubectl --kubeconfig /tmp/full create namespace old", time.Minute)
	run("a big file", "head -c 900000 /dev/zero | tr '\\0' x > /tmp/big", 10*time.Second)
	// The database's file can fill up while there is still room in it. Then Fjord brings it back, so filling goes on.
	// It writes slowly, as the etcd of the cluster that all this runs on may be on the same disk.
	// The names are counted, so that they can be deleted without listing it all: that is too much for the container.
	const fill = `n=$(cat /tmp/n 2>/dev/null || echo 0); for i in $(seq 1 40); do n=$((n+1)); echo $n > /tmp/n; kubectl --kubeconfig /tmp/full --request-timeout=30s create configmap big-$n --from-file=/tmp/big >/dev/null 2>/tmp/refused || { tail -c 300 /tmp/refused; exit 1; }; sleep 1; done`
	started := time.Now()
	within(t, 25*time.Minute, "a full cluster", func() (bool, string) {
		_, out := shell.run(fill, 5*time.Minute)
		k := read(ids["full"])
		return k.Storage == "FULL", k.Storage + " " + out
	})
	t.Logf("full after %s", time.Since(started).Round(time.Second))
	if rc, out := shell.run("kubectl --kubeconfig /tmp/full --request-timeout=30s create configmap one-more --from-literal=a=b", time.Minute); rc == 0 {
		t.Errorf("a full cluster takes more: %s", out)
	}
	// The console says so: these are changes first.
	if rc, out := shell.run("kubectl --kubeconfig /tmp/full --request-timeout=30s delete namespace old --wait=false", time.Minute); rc == 0 {
		t.Errorf("a full cluster deletes a namespace, but the console says that it does not: %s", out)
	}
	run("the other cluster takes changes", "kubectl --kubeconfig /tmp/other --request-timeout=30s create configmap here --from-literal=a=b", time.Minute)
	if k := read(ids["full"]); k.Status != "Running" {
		t.Errorf("the full cluster: %+v", k)
	}
	if k := read(ids["other"]); k.Storage != "" || k.Status != "Running" {
		t.Errorf("the other cluster: %+v", k)
	}

	run("make room", "seq 1 $(cat /tmp/n) | sed s/^/big-/ | xargs -n 20 kubectl --kubeconfig /tmp/full delete configmap --ignore-not-found --wait=false >/dev/null", 10*time.Minute)
	started = time.Now()
	within(t, 15*time.Minute, "the cluster to take changes again", func() (bool, string) {
		rc, out := shell.run("kubectl --kubeconfig /tmp/full --request-timeout=30s create configmap after --from-literal=a=b", time.Minute)
		return rc == 0, out
	})
	t.Logf("takes changes %s after the deletions", time.Since(started).Round(time.Second))
	run("the namespace goes now", "kubectl --kubeconfig /tmp/full delete namespace old --timeout=2m", 3*time.Minute)
	within(t, 2*time.Minute, "no word of a full cluster", func() (bool, string) { k := read(ids["full"]); return k.Storage == "", k.Storage })
}
