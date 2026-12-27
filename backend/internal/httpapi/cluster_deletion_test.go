package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// boundedProvisioner notes until when each deletion of a volume or snapshot may take.
type boundedProvisioner struct {
	*recordingProvisioner
	until    map[string]time.Time
	onDelete func()
}

func (p *boundedProvisioner) note(ctx context.Context, id string) {
	p.until[id], _ = ctx.Deadline() // zero when there is none
	if p.onDelete != nil {
		p.onDelete()
	}
}

func (p *boundedProvisioner) DeleteVolume(ctx context.Context, v domain.Volume) error {
	p.note(ctx, v.ID)
	return p.recordingProvisioner.DeleteVolume(ctx, v)
}

func (p *boundedProvisioner) DeleteSnapshot(ctx context.Context, s domain.Snapshot) error {
	p.note(ctx, s.ID)
	return p.recordingProvisioner.DeleteSnapshot(ctx, s)
}

func wantBounded(t *testing.T, what string, until time.Time) {
	t.Helper()
	if left := time.Until(until); left <= 0 || left > changeTimeout {
		t.Errorf("%s may take until %v", what, until)
	}
}

// The cluster has only so long to delete something, as the deletion keeps a transaction open and others wait for it.
func TestDeletionsInTheClusterAreBounded(t *testing.T) {
	store := &fakeCatalogStore{
		volumes:   []domain.Volume{{ID: "v", ProjectID: "platform", Name: "v"}},
		snapshots: []domain.Snapshot{{ID: "s", ProjectID: "platform", Name: "s"}},
	}
	p := &boundedProvisioner{recordingProvisioner: &recordingProvisioner{}, until: map[string]time.Time{}}
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: store, Provisioner: p, VolumeStateReader: fakeVolumeStates{},
		SnapshotStateReader: &fakeSnapshotReader{}})
	for id, path := range map[string]string{"v": "volumes/v", "s": "snapshots/s"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/projects/platform/"+path, nil))
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		wantBounded(t, path, p.until[id])
	}

	a := newAccountTest(t, reached, AccountOptions{ProjectLeftovers: func(ctx context.Context, _ string) ([]string, error) {
		until, _ := ctx.Deadline()
		wantBounded(t, "looking for what a project left", until)
		return nil, nil
	}})
	a.want(a.send("root", "DELETE", "/api/v1/admin/projects/other", ""), 204, "")
}

// Undoing a VM's new volumes, however many, is bounded as a whole: the VM and its VPC stay locked meanwhile. None stays
// attached to a VM that is not there because the cluster was slow with another.
func TestUndoingNewVolumesIsBounded(t *testing.T) {
	volumes := []domain.Volume{{ID: "a", ProjectID: "platform", VMID: "vm"}, {ID: "b", ProjectID: "platform", VMID: "vm"}}
	store := &fakeCatalogStore{volumes: slices.Clone(volumes)}
	p := &boundedProvisioner{recordingProvisioner: &recordingProvisioner{}, until: map[string]time.Time{}}
	p.onDelete = func() {
		for _, v := range store.volumes {
			if v.VMID != "" {
				t.Errorf("%s is attached while the cluster deletes", v.ID)
			}
		}
	}
	removeVolumes(context.Background(), store, p, volumes)
	wantBounded(t, "the first", p.until["a"])
	if !p.until["a"].Equal(p.until["b"]) || len(store.volumes) != 0 {
		t.Errorf("until %v and %v, %d left", p.until["a"], p.until["b"], len(store.volumes))
	}
}

// busyStore has no room for another deletion, and its images are being deleted.
type busyStore struct{ *fakeCatalogStore }

func (busyStore) DeleteImage(context.Context, string, string, time.Time, func()) error {
	return storepkg.ErrClusterBusy
}
func (busyStore) DeletePublicImage(context.Context, string, time.Time, func()) error {
	return storepkg.ErrClusterBusy
}
func (busyStore) DeleteVolume(context.Context, string, string, func(domain.Volume) error) error {
	return storepkg.ErrClusterBusy
}
func (busyStore) DeleteSnapshot(context.Context, string, string, func(domain.Snapshot) error) error {
	return storepkg.ErrClusterBusy
}
func (busyStore) CreateVirtualMachine(context.Context, string, domain.CreateVirtualMachineInput) (domain.VirtualMachineProvisioningPlan, error) {
	return domain.VirtualMachineProvisioningPlan{}, storepkg.ErrImageDeleting
}

func TestAnswersWhileOthersAreDeleted(t *testing.T) {
	store := busyStore{&fakeCatalogStore{
		volumes:   []domain.Volume{{ID: "v", ProjectID: "platform", Name: "v"}},
		snapshots: []domain.Snapshot{{ID: "s", ProjectID: "platform", Name: "s"}},
	}}
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: store, Provisioner: &recordingProvisioner{},
		VolumeStateReader: fakeVolumeStates{}, SnapshotStateReader: &fakeSnapshotReader{}, VPCNetworkingUnavailable: true})
	for _, c := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"DELETE", "/api/v1/projects/platform/images/i", "", 503, "CLUSTER_BUSY"},
		{"DELETE", "/api/v1/admin/images/i", "", 503, "CLUSTER_BUSY"},
		{"DELETE", "/api/v1/projects/platform/volumes/v", "", 503, "CLUSTER_BUSY"},
		{"DELETE", "/api/v1/projects/platform/snapshots/s", "", 503, "CLUSTER_BUSY"},
		{"POST", "/api/v1/projects/platform/vms", `{"name":"a","imageId":"i","machineTypeId":"m"}`, 409, "IMAGE_DELETING"},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if rec.Code != c.status || errorCode(t, rec) != c.code {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	writeAccountError(rec, "delete project", storepkg.ErrClusterBusy, "project")
	if rec.Code != 503 || errorCode(t, rec) != "CLUSTER_BUSY" {
		t.Errorf("project: %d %s", rec.Code, rec.Body.String())
	}
}
