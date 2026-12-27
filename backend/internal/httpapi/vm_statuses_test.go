package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// silentCluster answers nothing before who asks gives up.
type silentCluster struct {
	asked *deadlines // when who asks gives up, if not nil
	fakeStatusReader
	*fakeSnapshotReader
	NetworkStatusReader
	told map[string]string
}

func (s silentCluster) VirtualMachineStatuses(ctx context.Context, _ string, _ []domain.VirtualMachine) (map[string]string, error) {
	s.asked.note(ctx)
	if s.told != nil {
		return s.told, context.DeadlineExceeded
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s silentCluster) RootDiskStates(ctx context.Context, _ []domain.VirtualMachine) (map[string]kubevirt.RootDiskState, error) {
	s.asked.note(ctx)
	if s.told != nil {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s silentCluster) VirtualMachineIPs(ctx context.Context, _ string) (map[string]string, error) {
	s.asked.note(ctx)
	if s.told != nil {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type deadlines struct {
	mu    sync.Mutex
	noted []time.Time
}

func (d *deadlines) note(ctx context.Context) {
	if d == nil {
		return
	}
	at, _ := ctx.Deadline()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.noted = append(d.noted, at)
}

func TestVMsOfAClusterThatDoesNotAnswer(t *testing.T) {
	vms := []domain.VirtualMachine{
		{ID: "web", ProjectID: "platform", Status: "Provisioning"},
		{ID: "db", ProjectID: "platform", Status: "Provisioning"},
		{ID: "leaves", ProjectID: "platform", Status: domain.VirtualMachineDeleting},
		{ID: "reverts", ProjectID: "platform", Status: "Provisioning", RevertingTo: "s"},
	}
	list := func(cluster silentCluster) map[string]string {
		t.Helper()
		router := NewRouterWithDependencies(Dependencies{Store: &fakeCatalogStore{vms: vms}, StatusReader: cluster, SnapshotStateReader: cluster, NetworkStatusReader: cluster})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/projects/platform/vms", nil))
		var body struct{ Data []domain.VirtualMachine }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		got := map[string]string{}
		for _, vm := range body.Data {
			got[vm.ID] = vm.Status
		}
		return got
	}
	check := func(got map[string]string, web string) {
		t.Helper()
		for id, want := range map[string]string{"web": web, "db": "Unknown", "leaves": "Deleting", "reverts": "Reverting"} {
			if got[id] != want {
				t.Errorf("%s: %q, want %q", id, got[id], want)
			}
		}
	}
	// One limit for all that is read, so the list takes no longer than that.
	asked, start := &deadlines{}, time.Now()
	check(list(silentCluster{asked: asked}), "Unknown")
	if len(asked.noted) != 3 || asked.noted[0].Before(start.Add(statusReadTimeout)) || asked.noted[0].After(time.Now()) {
		t.Errorf("the cluster was asked until %v, and the list began at %v", asked.noted, start)
	}
	for _, at := range asked.noted {
		if !at.Equal(asked.noted[0]) {
			t.Errorf("the reads end at different times: %v", asked.noted)
		}
	}
	check(list(silentCluster{told: map[string]string{"web": "Running"}}), "Running")
}
