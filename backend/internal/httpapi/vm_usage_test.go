package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

type usageVMs struct {
	fakeCatalogStore
	vm  domain.VirtualMachine
	err error
}

func (s *usageVMs) GetVirtualMachine(_ context.Context, projectID, vmID string) (domain.VirtualMachine, error) {
	if s.err != nil {
		return domain.VirtualMachine{}, s.err
	}
	if projectID != s.vm.ProjectID || vmID != s.vm.ID {
		return domain.VirtualMachine{}, storepkg.ErrNotFound
	}
	return s.vm, nil
}

type fakeUsage struct {
	readings []domain.VMUsageReading
	since    time.Time
	saved    []time.Time
	deleted  []time.Time
	saveErr  error

	listed int
}

func (u *fakeUsage) SaveVMUsage(_ context.Context, at time.Time, _ []domain.VMUsageSample) error {
	if u.saveErr == nil {
		u.saved = append(u.saved, at)
	}
	return u.saveErr
}

func (u *fakeUsage) ListVMUsage(_ context.Context, _, _ string, since time.Time) ([]domain.VMUsageReading, error) {
	u.listed++
	u.since = since
	return u.readings, u.saveErr
}

func (u *fakeUsage) DeleteOldVMUsage(_ context.Context, before time.Time) error {
	u.deleted = append(u.deleted, before)
	return nil
}

type fakeUsageReader struct {
	unread map[string]error
	err    error
}

func (r fakeUsageReader) VirtualMachineUsage(context.Context) ([]domain.VMUsageSample, map[string]error, error) {
	return nil, r.unread, r.err
}

func TestVMUsageRounds(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 0, 0, 123456789, time.UTC)
	round := func(s *VMUsageSync) {
		s.failures.round(func() { s.round(context.Background()) })
		now = now.Add(time.Minute)
	}
	usage := &fakeUsage{}
	s := NewVMUsageSync(fakeUsageReader{unread: map[string]error{"n1": errors.New("busy")}}, usage)
	s.now = func() time.Time { return now }
	for range 61 {
		round(s)
	}
	if len(usage.saved) != 61 || usage.saved[0].Nanosecond() != 123456000 {
		t.Errorf("a node that cannot be read must not stop the round: %d, first %v", len(usage.saved), usage.saved)
	}
	if len(usage.deleted) != 2 || !usage.deleted[0].Equal(usage.saved[0].Add(-25*time.Hour)) {
		t.Errorf("old usage goes once an hour: %v", usage.deleted)
	}
	// Then nobody looked, which is not the same as finding all VMs off.
	usage = &fakeUsage{}
	s = NewVMUsageSync(fakeUsageReader{err: errors.New("the cluster is away")}, usage)
	round(s)
	if len(usage.saved) != 0 {
		t.Error("it saved a round that read nothing")
	}
	// A database in trouble is not asked for more.
	usage = &fakeUsage{saveErr: errors.New("full")}
	s = NewVMUsageSync(fakeUsageReader{}, usage)
	round(s)
	if len(usage.deleted) != 0 {
		t.Error("it went on to delete")
	}
}

func TestVMUsageRoundEndsInItsMinute(t *testing.T) {
	if whole := vmUsageReadWait + 2*vmUsageStoreWait; whole >= domain.VMUsageEvery {
		t.Errorf("a round can take %s", whole)
	}
}

func TestVMUsageRoute(t *testing.T) {
	now := time.Now()
	vms := &usageVMs{vm: domain.VirtualMachine{ID: "p-web", ProjectID: "p", CreatedAt: now.Add(-30 * time.Minute)}}
	usage := &fakeUsage{}
	router := NewRouterWithDependencies(Dependencies{Store: vms, VMUsage: usage})
	get := func(router http.Handler, path string) (*httptest.ResponseRecorder, vmUsageAnswer) {
		t.Helper()
		answer := httptest.NewRecorder()
		router.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, path, nil))
		var body struct{ Data vmUsageAnswer }
		if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return answer, body.Data
	}
	answer, got := get(router, "/api/v1/projects/p/vms/p-web/usage?range=1h")
	if answer.Code != 200 || got.StepSeconds != 60 || got.To.Sub(got.From) != time.Hour || got.To.After(now.Add(-domain.VMUsageEvery)) || now.Sub(got.To) > 3*time.Minute {
		t.Errorf("%d %+v", answer.Code, got)
	}
	if len(got.Points) < 27 || len(got.Points) > 30 || got.Points[0].At.Before(vms.vm.CreatedAt.Truncate(time.Minute)) {
		t.Errorf("%d points; none must be from before the VM was made", len(got.Points))
	}
	for _, p := range got.Points {
		if p.State != domain.VMUsageUnread || p.CPUPercent != nil {
			t.Fatalf("without any round: %+v", p)
		}
	}
	if usage.since.After(got.From.Add(-2 * time.Minute)) {
		t.Errorf("the first point needs the reading before it, asked since %s", usage.since)
	}
	vms.vm.CreatedAt = now.Add(-100 * time.Hour)
	if _, got = get(router, "/api/v1/projects/p/vms/p-web/usage?range=24h"); got.StepSeconds != 300 || len(got.Points) != 288 {
		t.Errorf("24h: %d points of %d s", len(got.Points), got.StepSeconds)
	}
	vms.vm.CreatedAt = now
	if answer, got = get(router, "/api/v1/projects/p/vms/p-web/usage?range=1h"); answer.Code != 200 || got.Points == nil || len(got.Points) != 0 {
		t.Errorf("a new VM: %d %+v", answer.Code, got)
	}

	usage.listed = 0
	for path, code := range map[string]int{
		"/api/v1/projects/p/vms/p-web/usage":              400,
		"/api/v1/projects/p/vms/p-web/usage?range=1y":     400,
		"/api/v1/projects/p/vms/p-none/usage?range=1h":    404,
		"/api/v1/projects/other/vms/p-web/usage?range=1h": 404,
	} {
		if answer, _ := get(router, path); answer.Code != code {
			t.Errorf("%s: %d", path, answer.Code)
		}
	}
	if usage.listed != 0 {
		t.Error("it read the usage of a VM that the project does not have")
	}
	if answer, _ = get(NewRouterWithDependencies(Dependencies{Store: vms}), "/api/v1/projects/p/vms/p-web/usage?range=1h"); answer.Code != 501 {
		t.Errorf("without KubeVirt: %d", answer.Code)
	}
	// One that cannot be read is not one that is gone.
	usage.saveErr = errors.New("slow")
	if answer, _ = get(router, "/api/v1/projects/p/vms/p-web/usage?range=1h"); answer.Code != 500 {
		t.Errorf("a failed read: %d", answer.Code)
	}
}
