package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// silentCluster answers nothing before who asks gives up.
type silentCluster struct {
	fakeStatusReader
	*fakeSnapshotReader
	NetworkStatusReader
	told map[string]string
}

func (s silentCluster) VirtualMachineStatuses(ctx context.Context, _ string, _ []domain.VirtualMachine) (map[string]string, error) {
	if s.told != nil {
		return s.told, context.DeadlineExceeded
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s silentCluster) RootDiskStates(ctx context.Context, _ []domain.VirtualMachine) (map[string]kubevirt.RootDiskState, error) {
	if s.told != nil {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s silentCluster) VirtualMachineIPs(ctx context.Context, _ string) (map[string]string, error) {
	if s.told != nil {
		return nil, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestVMsOfAClusterThatDoesNotAnswer(t *testing.T) {
	vms := []domain.VirtualMachine{
		{ID: "web", ProjectID: "platform", Status: "Provisioning"},
		{ID: "db", ProjectID: "platform", Status: "Provisioning"},
		{ID: "leaves", ProjectID: "platform", Status: domain.VirtualMachineDeleting},
		{ID: "reverts", ProjectID: "platform", Status: "Provisioning", RevertingTo: "s"},
	}
	list := func(cluster silentCluster) (map[string]string, time.Duration) {
		t.Helper()
		router := NewRouterWithDependencies(Dependencies{Store: &fakeCatalogStore{vms: vms}, StatusReader: cluster, SnapshotStateReader: cluster, NetworkStatusReader: cluster})
		w, start := httptest.NewRecorder(), time.Now()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/projects/platform/vms", nil))
		var body struct{ Data []domain.VirtualMachine }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		got := map[string]string{}
		for _, vm := range body.Data {
			got[vm.ID] = vm.Status
		}
		return got, time.Since(start)
	}
	check := func(got map[string]string, web string) {
		t.Helper()
		for id, want := range map[string]string{"web": web, "db": "Unknown", "leaves": "Deleting", "reverts": "Reverting"} {
			if got[id] != want {
				t.Errorf("%s: %q, want %q", id, got[id], want)
			}
		}
	}
	got, took := list(silentCluster{})
	check(got, "Unknown")
	if took > statusReadTimeout+time.Second {
		t.Errorf("the list took %v", took)
	}
	got, _ = list(silentCluster{told: map[string]string{"web": "Running"}})
	check(got, "Running")
}
