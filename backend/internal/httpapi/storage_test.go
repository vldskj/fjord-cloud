package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type fakeStorage struct {
	storages []domain.Storage
	listErr  error
	last     map[string]domain.StorageUsage
	usage    []domain.StorageUsage
	answers  []domain.StorageAnswer
	silences map[string]domain.StorageSilence
	err      error
	answered map[string]bool
	unread   map[string]error
	saved    []map[string]bool
	before   time.Time
}

func (s *fakeStorage) SaveStorageAnswers(_ context.Context, _ time.Time, answered map[string]bool) error {
	s.saved = append(s.saved, answered)
	return nil
}
func (s *fakeStorage) ListStorageAnswers(_ context.Context, storage string, _ time.Time) ([]domain.StorageAnswer, error) {
	if storage != "fast" {
		return nil, s.err
	}
	return s.answers, s.err
}
func (s *fakeStorage) StorageSilences(context.Context) (map[string]domain.StorageSilence, error) {
	return s.silences, s.err
}
func (s *fakeStorage) LastStorageUsage(context.Context) (map[string]domain.StorageUsage, error) {
	return s.last, s.err
}
func (s *fakeStorage) ListStorageUsage(_ context.Context, storage string, _ time.Time) ([]domain.StorageUsage, error) {
	if storage != "fast" {
		return nil, s.err
	}
	return s.usage, s.err
}
func (s *fakeStorage) DeleteOldStorageUsage(_ context.Context, before time.Time) error {
	s.before = before
	return nil
}
func (s *fakeStorage) StorageAllocation(context.Context) ([]domain.ProjectStorage, int64, error) {
	return []domain.ProjectStorage{{ProjectID: "web", ProjectName: "Web", StorageAmounts: domain.StorageAmounts{RootDiskBytes: 1, VolumeBytes: 2, ImageBytes: 3, SnapshotBytes: 4}}}, 9, s.err
}
func (s *fakeStorage) Storages(context.Context) ([]domain.Storage, error) {
	return s.storages, s.listErr
}
func (s *fakeStorage) Answers(context.Context) (map[string]bool, map[string]error) {
	return s.answered, s.unread
}

func TestStorageAnswerRound(t *testing.T) {
	storage := &fakeStorage{unread: map[string]error{"far": errors.New("no")}}
	sync := NewStorageAnswerSync(storage, storage)
	for _, answered := range []map[string]bool{{"fast": true, "slow": false}, {}} {
		storage.answered = answered
		sync.round(context.Background())
	}
	if len(storage.saved) != 1 || !storage.saved[0]["fast"] || len(storage.saved[0]) != 2 || len(sync.failures.logged) != 1 {
		t.Errorf("saved %v, failures %v", storage.saved, sync.failures.logged)
	}
	if kept := time.Since(storage.before); kept < domain.StorageUsageKept || kept > domain.StorageUsageKept+time.Minute {
		t.Errorf("keeps %v", kept)
	}
}

func TestStorageRoutes(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	storage := &fakeStorage{
		storages: []domain.Storage{
			{Name: "fast", Kind: domain.StorageNFS, VMDisks: true, Driver: "d", Server: "nfs.example.com", Path: "/export"},
			{Name: "slow", Kind: domain.StorageNFS, System: true, Driver: "d", Server: "nfs2.example.com", Path: "/export"},
			{Name: "new", Kind: domain.StorageUnread, System: true},
		},
		last:     map[string]domain.StorageUsage{"fast": {At: now, UsedBytes: 95, TotalBytes: 100}, "slow": {At: now, UsedBytes: 1, TotalBytes: 100}},
		silences: map[string]domain.StorageSilence{"slow": {Times: 2, First: now.Add(-time.Minute), Last: now}},
	}
	for i := range 10 {
		at := now.Add(time.Duration(i-9) * time.Minute)
		storage.usage = append(storage.usage, domain.StorageUsage{At: at, UsedBytes: 95, TotalBytes: 100})
		storage.answers = append(storage.answers, domain.StorageAnswer{At: at, Answered: true})
	}
	api := func(store StorageStore, storages StorageReader) accountTest {
		return newAccountTest(t, NewRouterWithDependencies(Dependencies{Version: "test", Store: &fakeCatalogStore{}, StatusReader: noopStatusReader{}, Storage: store, Storages: storages}), AccountOptions{})
	}
	a := api(storage, storage)
	has := func(path string, parts ...string) {
		t.Helper()
		w := a.send("root", "GET", "/api/v1/admin/"+path, "")
		for _, part := range parts {
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), part) {
				t.Errorf("%s has no %s: %d %s", path, part, w.Code, w.Body)
			}
		}
	}
	storage.listErr = errors.New("away") // what is known is shown all the same
	has("storages", `{"data":[{"name":"fast","kind":"nfs","vmDisks":true,"system":false,`, `"state":"veryLow","since":null`, `"usedBytes":95,"totalBytes":100},"allocatedBytes":19}`,
		`{"name":"slow"`, `"state":"noAnswer","since":"`, `"usedBytes":1,"totalBytes":100},"allocatedBytes":null}`,
		`{"name":"new","kind":"unread","vmDisks":false,"system":true,"driver":"","server":"","path":"","state":"unknown","since":null,"usage":null,"allocatedBytes":null}]`)
	has("storages/fast", `"server":"nfs.example.com","path":"/export"`, `"state":"veryLow"`, `"publicImageBytes":9`,
		`"projects":[{"projectId":"web","projectName":"Web","rootDiskBytes":1,"volumeBytes":2,"imageBytes":3,"snapshotBytes":4}]`)
	has("storages/slow", `"state":"noAnswer"`, `"projects":[],"publicImageBytes":0`)
	a.want(a.send("root", "GET", "/api/v1/admin/storages/other", ""), http.StatusNotFound, "STORAGE_NOT_FOUND")
	has("storages/fast/usage?range=1h", `"stepSeconds":60`, `"state":"ok","usedBytes":95`, `"totalBytes":100`)
	has("storages/fast/usage?range=7d", `"stepSeconds":1800`)
	has("storages/other/usage?range=1h", `"points":[]`, `"totalBytes":0`)
	a.want(a.send("root", "GET", "/api/v1/admin/storages/fast/usage?range=30d", ""), http.StatusBadRequest, "INVALID_RANGE")

	paths := []string{"storages", "storages/fast", "storages/fast/usage?range=1h"}
	for _, path := range paths {
		w := a.send("member", "GET", "/api/v1/admin/"+path, "")
		if strings.Contains(w.Body.String(), "example.com") {
			t.Error("a member sees the server")
		}
		a.want(w, http.StatusForbidden, "ADMIN_REQUIRED")
	}
	// The last there is stays, however old, but nothing is told by it.
	storage.last["fast"] = domain.StorageUsage{At: now.Add(-26 * time.Hour), UsedBytes: 1, TotalBytes: 2}
	has("storages", `"state":"unknown","since":null,"usage":{"at":"`)

	none := api(&fakeStorage{}, &fakeStorage{})
	if w := none.send("root", "GET", "/api/v1/admin/storages", ""); !strings.Contains(w.Body.String(), `{"data":[]}`) {
		t.Errorf("no storages: %s", w.Body)
	}

	storage.err = errors.New("nfs.example.com")
	b := api(nil, nil)
	for _, path := range paths {
		w := a.send("root", "GET", "/api/v1/admin/"+path, "")
		if strings.Contains(w.Body.String(), "example.com") {
			t.Errorf("%s repeats the error: %s", path, w.Body)
		}
		a.want(w, http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE")
		b.want(b.send("root", "GET", "/api/v1/admin/"+path, ""), http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED")
	}
}
