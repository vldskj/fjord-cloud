package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRefuseChangesLetsReadsAndLoginsThrough(t *testing.T) {
	handler := RefuseChanges(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for request, want := range map[[2]string]int{
		{"GET", "/api/v1/projects"}: 204, {"POST", "/api/v1/auth/login"}: 204, {"POST", "/api/v1/auth/logout"}: 204,
		{"PUT", "/api/v1/auth/password"}: 503, {"POST", "/api/v1/projects/p/vms"}: 503, {"DELETE", "/api/v1/admin/users/u"}: 503,
	} {
		answer := httptest.NewRecorder()
		if handler.ServeHTTP(answer, httptest.NewRequest(request[0], request[1], nil)); answer.Code != want {
			t.Errorf("%v: %d", request, answer.Code)
		}
	}
	console := httptest.NewRequest("GET", "/api/v1/projects/p/vms/v/console", nil)
	console.Header.Set("Upgrade", "websocket")
	answer := httptest.NewRecorder()
	if handler.ServeHTTP(answer, console); answer.Code != 503 {
		t.Errorf("a console is opened: %d", answer.Code)
	}
}
