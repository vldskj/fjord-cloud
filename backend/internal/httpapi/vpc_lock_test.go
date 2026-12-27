package httpapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func (v *vpcLocks) size() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.locks)
}

// A lock is kept while somebody holds it or waits for it, those who give up included, and no longer.
func TestLocksAreForgottenOnceUnused(t *testing.T) {
	locks, name := &vpcLocks{}, vmLock("web", "web-a")
	unlock, err := locks.lock(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	gone, leave := context.WithCancel(context.Background())
	leave()
	if _, err := locks.lock(gone, name); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// The one that gave up must not have taken the lock's entry with it.
	soon, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := locks.lock(soon, name); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a held lock was given out again: %v", err)
	}
	if n := locks.size(); n != 1 {
		t.Errorf("%d locks while one is held", n)
	}
	unlock()
	if n := locks.size(); n != 0 {
		t.Errorf("%d locks left", n)
	}
}

func TestLocksUnderLoad(t *testing.T) {
	locks := &vpcLocks{}
	inside := make([]int, 3) // each guarded by its lock only, for the race detector as well
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			for range 200 {
				i := rand.IntN(len(inside))
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(200))*time.Microsecond)
				unlock, err := locks.lock(ctx, volumeLock("web", fmt.Sprint(i)))
				if err == nil {
					if inside[i]++; inside[i] != 1 {
						t.Errorf("%d hold lock %d", inside[i], i)
					}
					inside[i]--
					unlock()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if n := locks.size(); n != 0 {
		t.Errorf("%d locks left", n)
	}
}

type unreadableNetworks struct{ *fakeCatalogStore }

func (unreadableNetworks) GetNetwork(context.Context, string, string) (domain.Network, error) {
	return domain.Network{}, errors.New("connection refused")
}

// A security group is made only in a VPC that was read: when it cannot be, the request ends without the VPC's lock.
func TestCreateSecurityGroupWhenTheVPCCannotBeRead(t *testing.T) {
	quietLog(t)
	store, locks := &fakeCatalogStore{}, &vpcLocks{}
	unlock, err := locks.lock(context.Background(), vpcLock("web-app"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	router := chi.NewRouter()
	securityGroupRoutes{store: unreadableNetworks{store}, provisioner: &recordingNetworkProvisioner{}, locks: locks}.register(router)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/web/security-groups",
		strings.NewReader(`{"name":"a","networkId":"web-app"}`)).WithContext(ctx))
	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "SECURITY_GROUP_FAILED" || len(store.groups) != 0 {
		t.Errorf("%d %s, %d groups", rec.Code, rec.Body.String(), len(store.groups))
	}
}
