package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// The console takes a list that is null for one that did not load.
func TestEmptyListsAreNotNull(t *testing.T) {
	router := NewRouter("test", &fakeCatalogStore{})
	for _, path := range []string{"/networks", "/vms", "/networks/platform-data/subnets"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform"+path, nil))
		if got := strings.TrimSpace(response.Body.String()); response.Code != http.StatusOK || got != `{"data":[]}` {
			t.Errorf("%s: %d %s", path, response.Code, got)
		}
	}
	for want, value := range map[string]any{
		`{"data":[]}`:                   []domain.Image(nil),
		`{"data":["a"]}`:                []string{"a"},
		`{"data":{"temporary":"word"}}`: map[string]string{"temporary": "word"},
		`{"data":null}`:                 nil,
	} {
		response := httptest.NewRecorder()
		writeJSON(response, http.StatusOK, map[string]any{"data": value})
		if got := strings.TrimSpace(response.Body.String()); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
