package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type fakeHostUsage struct {
	readings []domain.HostUsageReading
	storage  *domain.StorageUsage
	err      error

	saved   []domain.HostUsageSample
	stored  *domain.StorageUsage
	deleted int
	rounds  atomic.Int32
}

func (u *fakeHostUsage) SaveHostUsage(_ context.Context, _ time.Time, samples []domain.HostUsageSample, storage *domain.StorageUsage) error {
	u.saved, u.stored = samples, storage
	u.rounds.Add(1)
	return u.err
}

func (u *fakeHostUsage) ListHostUsage(_ context.Context, host string, since time.Time) ([]domain.HostUsageReading, error) {
	var found []domain.HostUsageReading
	for _, r := range u.readings {
		if (host == "" || r.Host == host) && !r.At.Before(since) {
			found = append(found, r)
		}
	}
	return found, u.err
}

func (u *fakeHostUsage) LastStorageUsage(context.Context) (*domain.StorageUsage, error) {
	return u.storage, u.err
}
func (u *fakeHostUsage) DeleteOldHostUsage(context.Context, time.Time) error { u.deleted++; return nil }

type fakeHostUsageReader struct{ usage *fakeHostUsage }

func (r fakeHostUsageReader) HostUsage(context.Context) ([]domain.HostUsageSample, *domain.StorageUsage, map[string]error, error) {
	return []domain.HostUsageSample{{Host: "kvm1"}}, r.usage.storage, map[string]error{"kvm1": errors.New("no")}, nil
}

func TestHostUsageRound(t *testing.T) {
	usage := &fakeHostUsage{storage: &domain.StorageUsage{TotalBytes: 5}}
	sync := NewHostUsageSync(fakeHostUsageReader{usage}, usage)
	sync.round(context.Background())
	if len(usage.saved) != 1 || usage.stored == nil || usage.deleted != 1 || len(sync.failures.logged) != 1 {
		t.Errorf("%+v, failures %v", usage, sync.failures.logged)
	}
}

// Until the API has looked at the hosts twice, one with a slow clock seems not to answer: that is not to be written down.
func TestHostUsageWaitsAtFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		usage := &fakeHostUsage{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go NewHostUsageSync(fakeHostUsageReader{usage}, usage).Run(ctx, time.Minute)
		for _, step := range []struct {
			wait time.Duration
			want int32
		}{{hostUsageFirst - time.Second, 0}, {2 * time.Second, 1}, {time.Minute, 2}} {
			time.Sleep(step.wait)
			synctest.Wait()
			if got := usage.rounds.Load(); got != step.want {
				t.Errorf("%d rounds, want %d", got, step.want)
			}
		}
	})
}

func TestHostUsageRoutes(t *testing.T) {
	// At full minutes, as an average over parts of two is 49.99999999999999.
	now, n := time.Now().Truncate(time.Minute), func(v int64) *int64 { return &v }
	usage := &fakeHostUsage{storage: &domain.StorageUsage{At: now, UsedBytes: 7, TotalBytes: 70}}
	for i := range 10 {
		at := now.Add(time.Duration(i-9) * time.Minute)
		usage.readings = append(usage.readings, domain.HostUsageReading{At: at, HostUsageSample: domain.HostUsageSample{
			Host: "kvm1", Answered: true, Cores: 2, CountedAt: &at, CPUNanos: n(int64(i) * 60e9), MemoryUsed: n(40), MemoryTotal: n(80), DiskUsed: n(5), DiskTotal: n(50)}})
	}
	hosts := fakeHosts{hosts: []domain.Host{{Name: "kvm1", Status: domain.HostReady}, {Name: "kvm2", Status: domain.HostReady}}}
	api := func(usage HostUsageStore) accountTest {
		return newAccountTest(t, NewRouterWithDependencies(Dependencies{Version: "test", Store: &fakeCatalogStore{}, StatusReader: noopStatusReader{}, Hosts: hosts, HostUsage: usage}), AccountOptions{})
	}
	a := api(usage)
	for path, parts := range map[string][]string{
		"hosts":                     {`"cpuPercent":50,"memoryBytes":40,"memoryTotalBytes":80,"diskBytes":5,"diskTotalBytes":50`},
		"hosts/kvm1":                {`"cpuPercent":50`},
		"hosts/kvm1/usage?range=1h": {`"stepSeconds":60`, `"state":"ok","cpuPercent":50,"memoryBytes":40,"diskBytes":5`, `"memoryTotalBytes":80,"diskTotalBytes":50`},
		"hosts/kvm2/usage?range=1h": {`"points":[]`},
		"storage":                   {`"usedBytes":7,"totalBytes":70`},
	} {
		w := a.send("root", "GET", "/api/v1/admin/"+path, "")
		for _, part := range parts {
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), part) {
				t.Errorf("%s has no %s: %d %s", path, part, w.Code, w.Body)
			}
		}
		if strings.Count(a.send("root", "GET", "/api/v1/admin/hosts", "").Body.String(), `"usage"`) != 1 {
			t.Error("a host that was never read has usage")
		}
		a.want(a.send("member", "GET", "/api/v1/admin/"+path, ""), http.StatusForbidden, "ADMIN_REQUIRED")
	}
	a.want(a.send("root", "GET", "/api/v1/admin/hosts/kvm1/usage", ""), http.StatusBadRequest, "INVALID_RANGE")

	usage.err = errors.New("no")
	a.want(a.send("root", "GET", "/api/v1/admin/hosts/kvm1/usage?range=24h", ""), http.StatusInternalServerError, "HOST_USAGE_UNAVAILABLE")
	a.want(a.send("root", "GET", "/api/v1/admin/storage", ""), http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE")
	if w := a.send("root", "GET", "/api/v1/admin/hosts", ""); w.Code != http.StatusOK {
		t.Errorf("the hosts without what they use: %d", w.Code)
	}
	b := api(nil)
	b.want(b.send("root", "GET", "/api/v1/admin/storage", ""), http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED")
}
