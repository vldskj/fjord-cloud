package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

const quotaAnswer = `{"error":{"code":"QUOTA_EXCEEDED","exceeded":[{"resource":"vms","requested":1,"used":10,"limit":10}],"message":"over the project's quota; vms: requested 1, used 10, limit 10"}}`

var overQuota = fmt.Errorf("create: %w", &storepkg.QuotaError{Exceeded: []domain.QuotaExcess{{Resource: domain.QuotaVMs, Requested: 1, Used: 10, Limit: 10}}})

func wantQuotaAnswer(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusConflict || strings.TrimSpace(w.Body.String()) != quotaAnswer {
		t.Errorf("%s: %d %s", what, w.Code, w.Body)
	}
}

func TestQuotaAnswers(t *testing.T) {
	for what, write := range map[string]func(w http.ResponseWriter){
		"volume":      func(w http.ResponseWriter) { writeVolumeError(w, 0, overQuota) },
		"snapshot":    func(w http.ResponseWriter) { writeSnapshotError(w, overQuota) },
		"container":   func(w http.ResponseWriter) { containerError("create", overQuota).write(w) },
		"floating ip": func(w http.ResponseWriter) { floatingIPError("allocate", overQuota).write(w) },
		"kubernetes":  func(w http.ResponseWriter) { kubernetesError("create", overQuota).write(w) },
	} {
		w := httptest.NewRecorder()
		write(w)
		wantQuotaAnswer(t, what, w)
	}

	provisioner := &recordingProvisioner{}
	store := &fakeCatalogStore{quotaErr: overQuota}
	router := NewRouterWithProvisioner("test", store, provisioner)
	send := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/projects/platform"+path, strings.NewReader(body)))
		return w
	}
	const vm = `{"name":"a","imageId":"platform-cirros","machineTypeId":"small","subnetId":"test-subnet"`
	wantQuotaAnswer(t, "vm", send("POST", "/vms", vm+`}`))
	wantQuotaAnswer(t, "vm with a volume", send("POST", "/vms", vm+`,"volumes":[{"name":"d","sizeGiB":1}]}`))
	wantQuotaAnswer(t, "image", send("POST", "/images", `{"name":"i","osType":"linux","sourceUrl":"https://example.com/a.img"}`))
	if len(store.volumes) != 0 || len(provisioner.plans) != 0 {
		t.Errorf("made in spite of it: %v %v", store.volumes, provisioner.plans)
	}
	if w := send("GET", "/usage", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"data":{"usage":{"vms":2},"quota":{"vms":3}}}` {
		t.Errorf("usage: %d %s", w.Code, w.Body)
	}
}

func TestSetProjectQuota(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	const mine = "/api/v1/admin/projects/mine"
	for body, want := range map[string]string{
		`{"quota":{"vms":3,"diskBytes":0,"cpuMillis":null}}`: `"quota":{"diskBytes":0,"vms":3}`,
		`{"quota":{}}`:   `"quota":{}`,
		`{"name":"New"}`: `"quota":null`, // the store is told to keep it
	} {
		if w := a.send("root", "PATCH", mine, body); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	a.want(a.send("root", "PATCH", mine, `{"quota":{"vms":-1}}`), 400, "INVALID_QUOTA")
	a.want(a.send("root", "PATCH", mine, `{"quota":{"cpus":1}}`), 400, "INVALID_QUOTA")
	a.want(a.send("root", "PATCH", mine, `{"quota":{"vms":"many"}}`), 400, "INVALID_JSON")
	a.want(a.send("member", "PATCH", mine, `{"quota":{}}`), 403, "ADMIN_REQUIRED")
}
