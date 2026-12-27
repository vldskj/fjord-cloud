//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const gib = int64(1) << 30

// testProject is a project that one test makes, so that nothing else counts in its usage.
type testProject struct {
	*env
	t    *testing.T
	id   string
	base string
}

// newProject makes a project and deletes it at the end. The ID is not given out again, so each run takes another.
func newProject(t *testing.T, e *env, prefix string) testProject {
	t.Helper()
	p := testProject{env: e, t: t, id: fmt.Sprintf("%s%d", prefix, time.Now().Unix()%10000000)}
	p.base = "/projects/" + p.id
	e.mustCall(t, http.MethodPost, "/admin/projects", map[string]string{"id": p.id, "name": "E2E " + p.id}, http.StatusCreated, nil)
	t.Cleanup(func() { e.deleteUntilGone(t, "/admin/projects/"+p.id) })
	return p
}

// emptyAtEnd deletes what the test leaves in the project, also what it did not expect to have made. Networks are for
// someSubnet, which has to come before this, as cleanups run backwards.
func (p testProject) emptyAtEnd() {
	p.t.Cleanup(func() {
		for _, kind := range []string{"kubernetes-clusters", "vms", "volumes", "images"} {
			var made struct{ Data []struct{ ID, Scope string } }
			retry(p.t, "listing the "+kind+" of "+p.id, func() (bool, string) {
				status, err := p.request(http.MethodGet, p.base+"/"+kind, nil, &made)
				// A cluster without Kubernetes refuses to list them.
				return err == nil && (status == http.StatusOK || status == http.StatusConflict && kind == "kubernetes-clusters"), fmt.Sprintf("%d %v", status, err)
			})
			for _, item := range made.Data {
				path := p.base + "/" + kind + "/" + item.ID
				switch {
				case item.Scope == "public":
				case kind == "kubernetes-clusters":
					p.deleteUntilGoneIn(p.t, path, 10*time.Minute)
				case kind == "vms":
					p.removeVM(item.ID)
				default:
					p.deleteUntilGone(p.t, path)
				}
			}
		}
	})
}

// removeVM deletes a VM without waiting for its guest. It does not stop the test, so that a cleanup goes on.
func (p testProject) removeVM(id string) {
	p.t.Helper()
	path := p.base + "/vms/" + id
	retry(p.t, "deleting "+path, func() (bool, string) {
		gone, state := p.tryDelete(path)
		if !gone {
			_, _ = p.request(http.MethodPost, path+"/force-stop", nil, nil)
		}
		return gone, state
	})
}

// limit sets the project's quota. What it leaves out has no limit.
func (p testProject) limit(quota map[string]int64) {
	p.t.Helper()
	p.mustCall(p.t, http.MethodPatch, "/admin/projects/"+p.id, map[string]any{"quota": quota}, http.StatusOK, nil)
}

func (p testProject) usage() map[string]int64 {
	p.t.Helper()
	var out struct {
		Data struct{ Usage map[string]int64 }
	}
	p.mustCall(p.t, http.MethodGet, p.base+"/usage", nil, http.StatusOK, &out)
	return out.Data.Usage
}

// ask sends a request and returns the status and the code of the error. It does not stop the test, so that it can run
// beside others.
func (p testProject) ask(method, path string, body any) (int, string) {
	var raw json.RawMessage
	status, err := p.request(method, p.base+path, body, &raw)
	if err != nil {
		return status, err.Error()
	}
	var out struct{ Error struct{ Code string } }
	_ = json.Unmarshal(raw, &out)
	return status, out.Error.Code
}

func (p testProject) refused(what, code, method, path string, body any) {
	p.t.Helper()
	if status, got := p.ask(method, path, body); status != http.StatusConflict || got != code {
		p.t.Errorf("%s: %d %s, want 409 %s", what, status, got, code)
	}
}

// holds names what the API and the cluster have of the project's VMs and disks, to tell that a refusal left nothing.
func (p testProject) holds() []string {
	p.t.Helper()
	found := []string{}
	for _, kind := range []string{"vms", "volumes"} {
		var made struct{ Data []vmView }
		p.mustCall(p.t, http.MethodGet, p.base+"/"+kind, nil, http.StatusOK, &made)
		for _, item := range made.Data {
			found = append(found, kind+" "+item.ID)
		}
	}
	disks, err := p.kube.Resource(gvrDV).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{LabelSelector: "fjord-cloud.io/project=" + p.id})
	if err != nil {
		p.t.Fatalf("list disks: %v", err)
	}
	for _, disk := range disks.Items {
		found = append(found, "disk "+disk.GetName())
	}
	machines, err := p.kube.Resource(gvrVM).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{LabelSelector: "fjord-cloud.io/project=" + p.id})
	if err != nil {
		p.t.Fatalf("list VMs: %v", err)
	}
	for _, machine := range machines.Items {
		found = append(found, "machine "+machine.GetName())
	}
	slices.Sort(found)
	return found
}

func (p testProject) wantUnchanged(what string, before []string) {
	p.t.Helper()
	time.Sleep(5 * time.Second) // for what would come late
	if after := p.holds(); !slices.Equal(before, after) {
		p.t.Errorf("%s left something: before %v, after %v", what, before, after)
	}
}

type sizedVM struct {
	ID, Status, SubnetID string
	CreatedAt            string // as it was sent, to be sent back
	CPU                  int64
	MemoryBytes          int64
	RootDiskBytes        int64
}

func (p testProject) readVM(id string) (sizedVM, string) {
	p.t.Helper()
	var out struct {
		Data struct {
			VirtualMachine sizedVM
			RuntimeStatus  string
		}
	}
	p.mustCall(p.t, http.MethodGet, p.base+"/vms/"+id, nil, http.StatusOK, &out)
	return out.Data.VirtualMachine, out.Data.RuntimeStatus
}

func (p testProject) waitStatus(id, want string) {
	p.t.Helper()
	eventually(p.t, 4*time.Minute, "VM "+id+" to be "+want, func() (bool, string) {
		_, status := p.readVM(id)
		return status == want, status
	})
}

func upload(name string) map[string]any {
	return map[string]any{"name": name, "osType": "linux", "source": "upload", "fileName": name + ".img", "fileBytes": 1 << 20,
		"header": base64.StdEncoding.EncodeToString(make([]byte, 512))}
}

// TestProjectQuotas goes over the limits of a project of its own: what is refused leaves nothing, also of requests at
// once, and a project that has too much already can still use and delete it. It has one small VM at a time.
func TestProjectQuotas(t *testing.T) {
	e := newEnv(t)
	c := newLBCluster(t, e)
	p := newProject(t, e, "e2equota")
	subnet := e.someSubnet(t, p.id, "private")
	p.emptyAtEnd()

	// Without limits.
	vmID := e.createVM(t, p.id, "a", subnet)
	var kept struct{ Data struct{ ID string } }
	e.mustCall(t, http.MethodPost, p.base+"/volumes", map[string]any{"name": "kept", "sizeGiB": 1}, http.StatusCreated, &kept)
	vm, _ := p.readVM(vmID)
	used := p.usage()
	if used["vms"] != 1 || used["cpuMillis"] != vm.CPU*1000 || used["memoryBytes"] != vm.MemoryBytes || used["diskBytes"] != vm.RootDiskBytes+gib {
		t.Errorf("usage %v of %+v and a volume of 1 GiB", used, vm)
	}
	e.waitRunning(t, p.id, vmID)

	// A volume too large, and then several at once of which one fits.
	p.limit(map[string]int64{"diskBytes": used["diskBytes"] + gib})
	before := p.holds()
	p.refused("a volume over the limit", "QUOTA_EXCEEDED", http.MethodPost, "/volumes", map[string]any{"name": "big", "sizeGiB": 2})
	p.wantUnchanged("a refused volume", before)
	var wg sync.WaitGroup
	var mu sync.Mutex
	answers := map[string]int{}
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, code := p.ask(http.MethodPost, "/volumes", map[string]any{"name": fmt.Sprintf("at-once-%d", i), "sizeGiB": 1})
			mu.Lock()
			defer mu.Unlock()
			answers[strings.TrimSpace(fmt.Sprint(status, " ", code))]++
		}()
	}
	wg.Wait()
	if answers["201"] != 1 || answers["409 QUOTA_EXCEEDED"] != 4 {
		t.Errorf("five volumes at once with room for one: %v", answers)
	}
	eventually(t, time.Minute, "one more volume and its disk", func() (bool, string) {
		now := p.holds()
		return len(now) == len(before)+2, fmt.Sprint(now)
	})
	time.Sleep(5 * time.Second)
	if now := p.holds(); len(now) != len(before)+2 {
		t.Errorf("after five at once: %v, before %v", now, before)
	}

	// A VM that fits, with a volume that does not.
	used = p.usage()
	p.limit(map[string]int64{"diskBytes": used["diskBytes"] + vm.RootDiskBytes})
	before = p.holds()
	body := map[string]any{"name": "b", "imageId": "platform-cirros", "machineTypeId": "small", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "cirros", "password": "gocubsgo"}, "volumes": []map[string]any{{"name": "with-b", "sizeGiB": 1}}}
	address := ""
	if subnet != "" {
		address = p.freeAddress(subnet)
		body["privateIp"] = address
	}
	p.refused("a VM with a volume over the limit", "QUOTA_EXCEEDED", http.MethodPost, "/vms", body)
	p.wantUnchanged("a refused VM", before)
	if address != "" {
		if traces := c.addressTraces(t, address, subnet); len(traces) > 0 {
			t.Errorf("a refused VM keeps %s: %v", address, traces)
		}
	}

	// Below what the project has: nothing stops, and all but more disks can be done.
	p.limit(map[string]int64{"diskBytes": 0})
	p.wantLimitInLog("diskBytes:0")
	if _, status := p.readVM(vmID); status != "Running" {
		t.Errorf("the VM is %s after the limit went below the usage", status)
	}
	p.refused("a volume in a project over its limit", "QUOTA_EXCEEDED", http.MethodPost, "/volumes", map[string]any{"name": "more", "sizeGiB": 1})
	e.deleteUntilGone(t, p.base+"/volumes/"+kept.Data.ID)
	e.mustCall(t, http.MethodPost, p.base+"/vms/"+vmID+"/stop", nil, http.StatusAccepted, nil)
	p.waitStatus(vmID, "Stopped")
	e.mustCall(t, http.MethodPost, p.base+"/vms/"+vmID+"/start", nil, http.StatusAccepted, nil)
	e.waitRunning(t, p.id, vmID)
	e.deleteVM(t, p.id, vmID)

	// Images that wait for their file, whatever the limits.
	p.limit(map[string]int64{})
	var waiting struct{ Data struct{ ID string } }
	for i := range 10 {
		e.mustCall(t, http.MethodPost, p.base+"/images", upload(fmt.Sprintf("up-%d", i)), http.StatusCreated, &waiting)
	}
	p.refused("an eleventh upload", "IMAGE_UPLOADS_PENDING", http.MethodPost, "/images", upload("up-10"))
	e.deleteUntilGone(t, p.base+"/images/"+waiting.Data.ID)
	e.mustCall(t, http.MethodPost, p.base+"/images", upload("up-10"), http.StatusCreated, nil)

	// The copy of an ISO in a VM's CD-ROM counts until it is taken out.
	iso := e.importAlpineISO(t, p.id, "q")
	was := p.usage()["diskBytes"]
	var installed struct{ Data sizedVM }
	e.mustCall(t, http.MethodPost, p.base+"/vms", map[string]any{"name": "iso", "machineTypeId": "small", "subnetId": subnet,
		"boot": map[string]string{"iso": iso, "osType": "linux"}}, http.StatusCreated, &installed)
	t.Cleanup(func() { p.removeVM(installed.Data.ID) }) // before the ISO, which it keeps
	if now := p.usage()["diskBytes"]; now != was+installed.Data.RootDiskBytes+gib {
		t.Errorf("disk usage went from %d to %d with a VM of %d and an ISO of 1 GiB", was, now, installed.Data.RootDiskBytes)
	}
	e.waitRunning(t, p.id, installed.Data.ID)
	e.mustCall(t, http.MethodPost, p.base+"/vms/"+installed.Data.ID+"/force-stop", nil, http.StatusAccepted, nil)
	p.waitStatus(installed.Data.ID, "Stopped")
	eventually(t, 2*time.Minute, "the ISO to be taken out", func() (bool, string) {
		status, code := p.ask(http.MethodDelete, "/vms/"+installed.Data.ID+"/cdroms/0", nil)
		return status == http.StatusNoContent, fmt.Sprint(status, " ", code)
	})
	if now := p.usage()["diskBytes"]; now != was+installed.Data.RootDiskBytes {
		t.Errorf("disk usage is %d without the ISO, want %d", now, was+installed.Data.RootDiskBytes)
	}
}

// wantLimitInLog looks for a limit in the newest page of what was done to the project.
func (p testProject) wantLimitInLog(limit string) {
	p.t.Helper()
	var log struct {
		Data struct {
			Entries []struct{ Action, Detail string }
		}
	}
	p.mustCall(p.t, http.MethodGet, "/admin/audit-logs?projectId="+p.id, nil, http.StatusOK, &log)
	for _, entry := range log.Data.Entries {
		if entry.Detail == limit && entry.Action == "PATCH /api/v1/admin/projects/{projectID}" {
			return
		}
	}
	p.t.Errorf("the audit log does not tell that the limit was set to %s: %+v", limit, log.Data.Entries)
}

// freeAddress is an address of a subnet that nothing has yet.
func (p testProject) freeAddress(subnet string) string {
	p.t.Helper()
	object, err := p.get(p.t, gvrSubnet, "", "fjord-subnet-"+subnet)
	if err != nil {
		p.t.Fatalf("read subnet %s: %v", subnet, err)
	}
	cidr, _, _ := unstructured.NestedString(object.Object, "spec", "cidrBlock")
	network, _, ok := strings.Cut(cidr, ".0/")
	if !ok {
		p.t.Fatalf("subnet %s has %q", subnet, cidr)
	}
	return network + ".77"
}

// TestKubernetesWorkerQuota adds workers to a cluster up to a limit, and beside ones that leave. It has at most two
// workers at a time.
func TestKubernetesWorkerQuota(t *testing.T) {
	e := newEnv(t)
	var health struct {
		Kubernetes bool     `json:"kubernetes"`
		Versions   []string `json:"kubernetesVersions"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if !health.Kubernetes || len(health.Versions) == 0 {
		t.Skipf("the cluster offers no Kubernetes: %+v", health)
	}
	p := newProject(t, e, "e2eworkers")
	var machine struct{ Data struct{ ID string } }
	e.mustCall(t, http.MethodPost, "/admin/machine-types", map[string]any{"name": p.id, "cpu": 2, "memoryBytes": 2 * gib, "rootDiskBytes": 20 * gib}, http.StatusCreated, &machine)
	t.Cleanup(func() { e.deleteUntilGone(t, "/admin/machine-types/"+machine.Data.ID) })
	subnet := e.someSubnet(t, p.id, "public")
	p.emptyAtEnd()

	p.limit(map[string]int64{"kubernetesWorkers": 1})
	var made struct{ Data kubernetesView }
	e.mustCall(t, http.MethodPost, p.base+"/kubernetes-clusters", map[string]any{"name": "k", "version": slices.Max(health.Versions), "subnetId": subnet,
		"machineTypeId": machine.Data.ID, "workerCount": 1}, http.StatusCreated, &made)
	path := "/kubernetes-clusters/" + made.Data.ID
	read := func() kubernetesView {
		t.Helper()
		var out struct{ Data kubernetesView }
		e.mustCall(t, http.MethodGet, p.base+path, nil, http.StatusOK, &out)
		if len(out.Data.Workers) > 2 {
			t.Fatalf("%d workers at once: %+v", len(out.Data.Workers), out.Data)
		}
		return out.Data
	}
	settle := func(count int) {
		t.Helper()
		eventually(t, 15*time.Minute, fmt.Sprintf("%d workers", count), func() (bool, string) {
			now := read()
			return now.settled(count), fmt.Sprintf("%+v", now)
		})
	}
	workers := func(n int) map[string]any { return map[string]any{"workerCount": n} }
	settle(1)

	p.refused("a second worker", "QUOTA_EXCEEDED", http.MethodPut, path+"/worker-count", workers(2))
	p.limit(map[string]int64{"kubernetesWorkers": 2})
	e.mustCall(t, http.MethodPut, p.base+path+"/worker-count", workers(2), http.StatusAccepted, nil)
	settle(2)

	// New ones do not wait for those that leave, so both count.
	e.mustCall(t, http.MethodPut, p.base+path+"/worker-count", workers(0), http.StatusAccepted, nil)
	leaving := func(k kubernetesView) (n int) {
		for _, w := range k.Workers {
			if w.Status == "Deleting" {
				n++
			}
		}
		return n
	}
	// One is enough, should the other be gone already: with two new ones that is three.
	within(t, 3*time.Minute, "workers to leave", func() (bool, string) {
		now := read()
		return leaving(now) >= 1, fmt.Sprintf("%+v", now)
	})
	p.refused("two workers beside those that leave", "QUOTA_EXCEEDED", http.MethodPut, path+"/worker-count", workers(2))
	eventually(t, 10*time.Minute, "two workers after the others have left", func() (bool, string) {
		status, code := p.ask(http.MethodPut, path+"/worker-count", workers(2))
		if status != http.StatusAccepted && code != "QUOTA_EXCEEDED" {
			t.Fatalf("two workers: %d %s", status, code)
		}
		return status == http.StatusAccepted, code
	})
	settle(2)

	p.limit(map[string]int64{"kubernetesWorkers": 1})
	e.mustCall(t, http.MethodPut, p.base+path+"/worker-count", workers(1), http.StatusAccepted, nil)
	settle(1)
}

// TestRequestsMeanWhatWasSeen deletes things and makes them again under the same name, which gives them the same ID. A
// request that says it means the first ones must leave the second ones alone.
func TestRequestsMeanWhatWasSeen(t *testing.T) {
	e := newEnv(t)
	p := newProject(t, e, "e2eseen")
	subnet := e.someSubnet(t, p.id, "private")
	p.emptyAtEnd()
	means := func(createdAt string) string { return "?createdAt=" + url.QueryEscape(createdAt) }

	vmID := e.createVM(t, p.id, "web", subnet)
	first, _ := p.readVM(vmID)
	e.waitRunning(t, p.id, vmID)
	e.deleteVM(t, p.id, vmID)
	if again := e.createVM(t, p.id, "web", subnet); again != vmID {
		t.Fatalf("made again as %s, not %s", again, vmID)
	}
	e.waitRunning(t, p.id, vmID)
	before, err := e.get(t, gvrVMI, vmNamespace, vmID)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"/stop", "/force-stop", "/restart", "/start"} {
		p.refused("the first VM:"+action, "RECREATED", http.MethodPost, "/vms/"+vmID+action+means(first.CreatedAt), nil)
	}
	p.refused("deleting the first VM", "RECREATED", http.MethodDelete, "/vms/"+vmID+means(first.CreatedAt), nil)
	time.Sleep(15 * time.Second)
	after, err := e.get(t, gvrVMI, vmNamespace, vmID)
	if err != nil || after.GetUID() != before.GetUID() || after.GetDeletionTimestamp() != nil {
		t.Fatalf("the second VM did not run on: %v", err)
	}
	second, status := p.readVM(vmID)
	if status != "Running" || second.CreatedAt == first.CreatedAt {
		t.Fatalf("the second VM is %s, made %s", status, second.CreatedAt)
	}
	if status, code := p.ask(http.MethodPost, "/vms/"+vmID+"/stop"+means(second.CreatedAt), nil); status != http.StatusAccepted {
		t.Errorf("stop the second VM: %d %s", status, code)
	}
	p.waitStatus(vmID, "Stopped")
	if status, code := p.ask(http.MethodDelete, "/vms/"+vmID+means(second.CreatedAt), nil); status != http.StatusNoContent && status != http.StatusAccepted {
		t.Errorf("delete the second VM: %d %s", status, code)
	}

	// The others that have an ID made from their name.
	for _, kind := range []struct {
		path string
		body map[string]any
	}{
		{"/images", upload("seen")},
		{"/networks", map[string]any{"name": "seen", "cidr": "10.89.0.0/16"}},
	} {
		if kind.path == "/networks" && subnet == "" {
			continue
		}
		var one, two struct {
			Data struct{ ID, CreatedAt string }
		}
		e.mustCall(t, http.MethodPost, p.base+kind.path, kind.body, http.StatusCreated, &one)
		path := kind.path + "/" + one.Data.ID
		if kind.path == "/networks" {
			t.Cleanup(func() { e.deleteUntilGone(t, p.base+path) })
		}
		e.deleteUntilGone(t, p.base+path)
		e.mustCall(t, http.MethodPost, p.base+kind.path, kind.body, http.StatusCreated, &two)
		if two.Data.ID != one.Data.ID {
			t.Fatalf("%s: made again as %s, not %s", kind.path, two.Data.ID, one.Data.ID)
		}
		p.refused("deleting the first of "+kind.path, "RECREATED", http.MethodDelete, path+means(one.Data.CreatedAt), nil)
		e.mustCall(t, http.MethodDelete, p.base+path+means(two.Data.CreatedAt), nil, http.StatusNoContent, nil)
	}
}
