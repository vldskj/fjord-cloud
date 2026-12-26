package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// held is an API whose requests stay until it lets them go.
type held struct {
	started chan struct{}
	release chan struct{}
}

func newHeld() held { return held{make(chan struct{}), make(chan struct{})} }

func (h held) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.started <- struct{}{}
	<-h.release
	w.WriteHeader(http.StatusTeapot)
}

// hold sends n requests that stay, and returns what lets them go and waits for their end.
func (h held) hold(a accountTest, n int, user, method, path string) func() {
	var wait sync.WaitGroup
	for range n {
		wait.Add(1)
		go func() {
			defer wait.Done()
			r := httptest.NewRequest(method, path, strings.NewReader(""))
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-" + user})
			a.api.ServeHTTP(httptest.NewRecorder(), r)
		}()
		<-h.started
	}
	return func() { close(h.release); wait.Wait() }
}

func TestRequestsAtOnceOfAUser(t *testing.T) {
	h := newHeld()
	a := newAccountTest(t, h, AccountOptions{})
	end := h.hold(a, maxRequestsAtOnce, "member", "GET", "/api/v1/projects/mine/vms")
	a.want(a.send("member", "GET", "/api/v1/projects/mine/vms", ""), http.StatusTooManyRequests, "TOO_MANY_REQUESTS")
	// Who one is and logging out always work, and so does everything for others.
	a.want(a.send("member", "GET", "/api/v1/auth/me", ""), http.StatusOK, "")
	a.want(a.send("root", "GET", "/api/v1/admin/users", ""), http.StatusOK, "")
	end()
	go func() { <-h.started }()
	a.want(a.send("member", "GET", "/api/v1/projects/mine/vms", ""), http.StatusTeapot, "")
}

func TestUploadsAtOnceOfAUser(t *testing.T) {
	h := newHeld()
	a := newAccountTest(t, h, AccountOptions{})
	end := h.hold(a, maxUploadsAtOnce, "member", "PUT", "/api/v1/projects/mine/images/mine-a/upload")
	a.want(a.send("member", "PUT", "/api/v1/projects/mine/images/mine-b/upload", ""), http.StatusTooManyRequests, "TOO_MANY_UPLOADS")
	go func() { <-h.started }()
	end()
	a.want(a.send("member", "GET", "/api/v1/projects/mine/images", ""), http.StatusTeapot, "")
}

// An image must not be registered when its file could not follow.
func TestUploadIsRefusedWhenRegistered(t *testing.T) {
	registered := false
	h := newHeld()
	a := newAccountTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			h.ServeHTTP(w, r)
			return
		}
		if refuseWithoutUploadRoom(w, r) {
			return
		}
		registered = true
	}), AccountOptions{})
	end := h.hold(a, maxUploadsAtOnce, "member", "PUT", "/api/v1/projects/mine/images/mine-a/upload")
	a.want(a.send("member", "POST", "/api/v1/projects/mine/images", "{}"), http.StatusTooManyRequests, "TOO_MANY_UPLOADS")
	if registered {
		t.Error("it was registered")
	}
	a.want(a.send("root", "POST", "/api/v1/projects/mine/images", "{}"), http.StatusOK, "")
	end()
	a.want(a.send("member", "POST", "/api/v1/projects/mine/images", "{}"), http.StatusOK, "")
}

func TestChangesPerMinuteOfAUser(t *testing.T) {
	now := time.Now()
	audit := &fakeAudit{}
	a := newAccountTest(t, reached, AccountOptions{ChangesPerMinute: 3, Now: func() time.Time { return now }, Audit: audit})
	change := func(user string) *httptest.ResponseRecorder {
		return a.send(user, "POST", "/api/v1/projects/mine/vms", "{}")
	}
	for range 3 {
		a.want(change("member"), http.StatusTeapot, "")
	}
	audit.take()
	now = now.Add(20*time.Second + time.Millisecond)
	refused := change("member")
	a.want(refused, http.StatusTooManyRequests, "TOO_MANY_CHANGES")
	if after := refused.Header().Get("Retry-After"); after != "40" || !strings.Contains(refused.Body.String(), "40 seconds") {
		t.Errorf("Retry-After %q: %s", after, refused.Body)
	}
	// The log has it without what the path names. The API here has no routes, so the password's is asked for.
	a.want(a.send("member", "PUT", "/api/v1/auth/password", "{}"), http.StatusTooManyRequests, "TOO_MANY_CHANGES")
	if got := audit.take(); len(got) != 1 || got[0].UserID != "member" || got[0].Status != http.StatusTooManyRequests || got[0].TargetID != "" {
		t.Errorf("audit: %+v", got)
	}
	a.want(a.send("member", "GET", "/api/v1/projects/mine/vms", ""), http.StatusTeapot, "")
	a.want(change("root"), http.StatusTeapot, "")
	now = now.Add(40 * time.Second)
	a.want(change("member"), http.StatusTeapot, "")
	a.want(a.send("member", "POST", "/api/v1/auth/logout", ""), http.StatusNoContent, "")
}
