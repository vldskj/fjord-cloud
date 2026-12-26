package httpapi

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const (
	// maxRequestsAtOnce is far more than the console has open, with a few consoles and logs in several tabs.
	maxRequestsAtOnce = 60
	// maxUploadsAtOnce is lower, as every upload writes to the storage that all VMs share.
	maxUploadsAtOnce = 3
	// changesPerMinute is about five times what the end-to-end tests make as one user.
	changesPerMinute = 120
)

// userLimits keeps one user from taking the API, the cluster behind it or the audit log from everybody else. It counts
// per user, not per address: behind a load balancer all may come from the same one. The API runs as a single replica,
// so counting in the process is enough.
type userLimits struct {
	mu        sync.Mutex
	now       func() time.Time
	perMinute int
	users     map[string]*userUse
}

type userUse struct {
	running, uploads int
	changes          int
	until            time.Time // when changes starts over
}

func newUserLimits(now func() time.Time, perMinute int) *userLimits {
	return &userLimits{now: now, perMinute: perMinute, users: map[string]*userUse{}}
}

// begin counts a request. It returns what to call at its end, or the answer to a user who has too many.
func (l *userLimits) begin(user string, change, upload bool) (func(), *apiError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for id, use := range l.users {
		if use.running == 0 && !now.Before(use.until) {
			delete(l.users, id)
		}
	}
	use := l.users[user]
	if use == nil {
		use = &userUse{}
		l.users[user] = use
	}
	if !now.Before(use.until) {
		use.changes, use.until = 0, now.Add(time.Minute)
	}
	switch {
	case upload && use.uploads >= maxUploadsAtOnce:
		return nil, errTooManyUploads
	case use.running >= maxRequestsAtOnce, change && use.changes >= l.perMinute:
		return nil, errTooManyRequests
	}
	use.running++
	if change {
		use.changes++
	}
	if upload {
		use.uploads++
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		use.running--
		if upload {
			use.uploads--
		}
	}, nil
}

var (
	errTooManyRequests = &apiError{http.StatusTooManyRequests, "TOO_MANY_REQUESTS", "too many requests; try again in a minute"}
	errTooManyUploads  = &apiError{http.StatusTooManyRequests, "TOO_MANY_UPLOADS", "too many uploads at once; wait for one to finish"}
)

// limited serves a request of somebody logged in unless they have too many.
func (a *accounts) limited(w http.ResponseWriter, r *http.Request, user domain.User, serve http.HandlerFunc) {
	if r.URL.Path == "/api/v1/auth/me" || r.URL.Path == "/api/v1/auth/logout" {
		serve(w, r) // the console needs both to work at all
		return
	}
	upload := r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/upload")
	done, refused := a.limits.begin(user.ID, !readsOnly(r), upload)
	if refused != nil {
		a.auditLimited(r, user, refused)
		w.Header().Set("Retry-After", "60")
		refused.write(w)
		return
	}
	defer done()
	serve(w, r)
}

// auditLimited writes that somebody was refused for having too many requests, without what they were for: IDs in a path
// can be made up, and each would be a line of its own.
func (a *accounts) auditLimited(r *http.Request, user domain.User, refused *apiError) {
	entry, ok := a.auditEntry(r)
	if a.options.Audit == nil || !ok {
		log.Printf("%s: %s", user.ID, refused.message)
		return
	}
	a.countAudit(context.WithoutCancel(r.Context()), domain.AuditEntry{UserID: user.ID, Action: entry.Action, Status: refused.status, ErrorCode: refused.code})
}
