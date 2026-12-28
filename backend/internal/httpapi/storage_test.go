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
	usage    []domain.StorageUsage
	answers  []domain.StorageAnswer
	silence  domain.StorageSilence
	class    domain.StorageClass
	classErr error
	err      error
	answered *bool
	saved    []bool
	before   time.Time
}

func (s *fakeStorage) SaveStorageAnswer(_ context.Context, _ time.Time, answered bool) error {
	s.saved = append(s.saved, answered)
	return nil
}
func (s *fakeStorage) ListStorageAnswers(context.Context, time.Time) ([]domain.StorageAnswer, error) {
	return s.answers, s.err
}
func (s *fakeStorage) StorageSilence(context.Context) (domain.StorageSilence, error) {
	return s.silence, s.err
}
func (s *fakeStorage) ListStorageUsage(context.Context, time.Time) ([]domain.StorageUsage, error) {
	return s.usage, s.err
}
func (s *fakeStorage) DeleteOldStorageUsage(_ context.Context, before time.Time) error {
	s.before = before
	return nil
}
func (s *fakeStorage) StorageAllocation(context.Context) ([]domain.ProjectStorage, int64, error) {
	return []domain.ProjectStorage{{ProjectID: "web", ProjectName: "Web", StorageAmounts: domain.StorageAmounts{RootDiskBytes: 1, VolumeBytes: 2, ImageBytes: 3, SnapshotBytes: 4}}}, 9, s.err
}
func (s *fakeStorage) StorageClass(context.Context) (domain.StorageClass, error) {
	return s.class, s.classErr
}
func (s *fakeStorage) StorageAnswers(context.Context) (*bool, error) { return s.answered, s.err }

func TestStorageAnswerRound(t *testing.T) {
	yes, no := true, false
	storage := &fakeStorage{}
	sync := NewStorageAnswerSync(storage, storage)
	for _, answered := range []*bool{&yes, nil, &no} {
		storage.answered = answered
		sync.round(context.Background())
	}
	if len(storage.saved) != 2 || !storage.saved[0] || storage.saved[1] {
		t.Errorf("saved %v", storage.saved)
	}
	if kept := time.Since(storage.before); kept < domain.StorageUsageKept || kept > domain.StorageUsageKept+time.Minute {
		t.Errorf("keeps %v", kept)
	}
	storage.err = errors.New("no")
	sync.round(context.Background())
	if len(storage.saved) != 2 {
		t.Error("saved what is not known")
	}
}

func TestStorageRoutes(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	storage := &fakeStorage{class: domain.StorageClass{Name: "fast", Kind: domain.StorageNFS, Driver: "d", Server: "nfs.example.com", Path: "/export"}}
	for i := range 10 {
		at := now.Add(time.Duration(i-9) * time.Minute)
		storage.usage = append(storage.usage, domain.StorageUsage{At: at, UsedBytes: 85, TotalBytes: 100})
		storage.answers = append(storage.answers, domain.StorageAnswer{At: at, Answered: true})
	}
	last := &fakeHostUsage{storage: &storage.usage[9]}
	api := func(store StorageStore, class StorageClassReader) accountTest {
		return newAccountTest(t, NewRouterWithDependencies(Dependencies{Version: "test", Store: &fakeCatalogStore{}, StatusReader: noopStatusReader{}, HostUsage: last, Storage: store, StorageClass: class}), AccountOptions{})
	}
	a := api(storage, storage)
	has := func(path string, parts ...string) {
		t.Helper()
		w := a.send("root", "GET", "/api/v1/admin/storage/"+path, "")
		for _, part := range parts {
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), part) {
				t.Errorf("%s has no %s: %d %s", path, part, w.Code, w.Body)
			}
		}
	}
	has("detail", `"class":{"name":"fast","kind":"nfs","driver":"d","server":"nfs.example.com","path":"/export"}`, `"state":"low","since":null`, `"usedBytes":85,"totalBytes":100`,
		`"projects":[{"projectId":"web","projectName":"Web","rootDiskBytes":1,"volumeBytes":2,"imageBytes":3,"snapshotBytes":4}]`, `"publicImageBytes":9`)
	has("usage?range=1h", `"stepSeconds":60`, `"state":"ok","usedBytes":85`, `"totalBytes":100`)
	has("usage?range=7d", `"stepSeconds":1800`)
	a.want(a.send("root", "GET", "/api/v1/admin/storage/usage?range=30d", ""), http.StatusBadRequest, "INVALID_RANGE")
	for _, path := range []string{"detail", "usage?range=1h"} {
		w := a.send("member", "GET", "/api/v1/admin/storage/"+path, "")
		if strings.Contains(w.Body.String(), "nfs.example.com") {
			t.Error("a member sees the server")
		}
		a.want(w, http.StatusForbidden, "ADMIN_REQUIRED")
	}

	storage.silence = domain.StorageSilence{Times: 2, First: now.Add(-time.Minute), Last: now}
	storage.classErr = errors.New("nfs.example.com is gone")
	has("detail", `"class":null`, `"state":"noAnswer","since":"`, `"usedBytes":85`)

	storage.usage, storage.answers = nil, nil
	has("usage?range=1h", `"points":[]`, `"totalBytes":0`)

	storage.err = errors.New("nfs.example.com")
	for _, path := range []string{"detail", "usage?range=1h"} {
		w := a.send("root", "GET", "/api/v1/admin/storage/"+path, "")
		if strings.Contains(w.Body.String(), "example.com") {
			t.Errorf("%s repeats the error: %s", path, w.Body)
		}
		a.want(w, http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE")
	}
	b := api(nil, nil)
	b.want(b.send("root", "GET", "/api/v1/admin/storage/detail", ""), http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED")

	// The card shows what is a day old at the most; the storage itself is kept for longer.
	last.storage = &domain.StorageUsage{At: now.Add(-26 * time.Hour), UsedBytes: 1, TotalBytes: 2}
	if w := a.send("root", "GET", "/api/v1/admin/storage", ""); !strings.Contains(w.Body.String(), `"data":null`) {
		t.Errorf("the card: %s", w.Body)
	}
}
