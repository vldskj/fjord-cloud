package httpapi

import "net/http"

// RefuseChanges is around the API while it is read only: it works on a copy of the database, so a change would be lost,
// and it knows neither the addresses in use nor the rules there are now. Only logging in stays open.
func RefuseChanges(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Consoles are opened with GET.
		reads := (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions) && r.Header.Get("Upgrade") == ""
		if !reads && r.URL.Path != "/api/v1/auth/login" && r.URL.Path != "/api/v1/auth/logout" {
			writeError(w, http.StatusServiceUnavailable, "READ_ONLY", "a restored database is being checked; nothing can be changed until that is done")
			return
		}
		next.ServeHTTP(w, r)
	})
}
