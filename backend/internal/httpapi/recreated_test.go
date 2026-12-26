package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestDeleteMeansTheOneThatWasSeen(t *testing.T) {
	now := time.Date(2026, 12, 27, 3, 4, 5, 678901000, time.UTC)
	newRouter := func() (http.Handler, *recordingProvisioner) {
		p := &recordingProvisioner{}
		return NewRouterWithProvisioner("test", &fakeCatalogStore{
			vms: []domain.VirtualMachine{{ID: "p-vm", ProjectID: "p", Name: "vm", CreatedAt: now}},
			images: []domain.Image{{ID: "p-i", ProjectID: "p", Name: "i", Status: "Ready", Scope: "project", CreatedAt: now},
				{ID: "public-i", Name: "i", Status: "Ready", Scope: "public", CreatedAt: now}},
			networks: []domain.Network{{ID: "p-n", ProjectID: "p", Name: "n", CreatedAt: now}, {ID: "p-m", ProjectID: "p", Name: "m", CreatedAt: now}},
			subnets:  []domain.Subnet{{ID: "p-m-s", ProjectID: "p", NetworkID: "p-m", Name: "s", Type: "private", CreatedAt: now}},
		}, p), p
	}
	for _, path := range []string{"/projects/p/vms/p-vm", "/projects/p/images/p-i", "/admin/images/public-i", "/projects/p/networks/p-n", "/projects/p/networks/p-m/subnets/p-m-s"} {
		router, p := newRouter()
		remove := func(createdAt string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			query := ""
			if createdAt != "" {
				query = "?createdAt=" + url.QueryEscape(createdAt)
			}
			router.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1"+path+query, nil))
			return w
		}
		if w := remove("yesterday"); w.Code != 400 || errorCode(t, w) != "INVALID_CREATED_AT" {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		// Twice: the one there is stays.
		for range 2 {
			if w := remove(now.Add(-time.Microsecond).Format(time.RFC3339Nano)); w.Code != 409 || errorCode(t, w) != "RECREATED" {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
		}
		if len(p.deletedVMs) != 0 {
			t.Errorf("deleted %v", p.deletedVMs)
		}
		if w := remove(now.In(time.FixedZone("", 9*3600)).Format(time.RFC3339Nano)); w.Code != 204 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		// An older console does not say which.
		router, _ = newRouter()
		if w := remove(""); w.Code != 204 {
			t.Errorf("%s without a time: %d %s", path, w.Code, w.Body)
		}
	}
}
