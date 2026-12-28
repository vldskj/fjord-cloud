package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// syncLogInterval is how often the loop logs a failure that goes on.
const syncLogInterval = 10 * time.Minute

// syncDeleteTimeout is how long the loop waits for a pod to go, holding the lock of the VPC. It is short, as a
// pod on a dead node stays for long; a later round goes on.
const syncDeleteTimeout = 5 * time.Second

// syncAddressRounds is how many rounds a load balancer is left as it is because a running target has no known
// address. After that it is written without the target.
const syncAddressRounds = 3

// LoadBalancerSync keeps load balancers in the cluster as the database has them, with their targets' current
// addresses: a VM that is started again may get another one. It also finishes what a failed request left, and
// deletes the load balancers marked for it.
type LoadBalancerSync struct {
	routes   loadBalancerRoutes
	failures failureLog
	retries  syncRetries
	// waited counts the rounds a load balancer has been left as it is, by ID.
	waited   map[string]int
	waitedMu sync.Mutex
}

// Run syncs once and then at every interval until ctx ends.
func (s *LoadBalancerSync) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// round writes the load balancers that differ from what was last written. One that fails does not stop the
// others, and is tried again in a later round.
func (s *LoadBalancerSync) round(ctx context.Context) {
	round := s.retries.begin(time.Now())
	s.look(ctx, round)
	s.failures.log(round.end()) // not after a panic, which leaves unsaid what still fails
}

// look brings every load balancer up to date and notes in round what fails.
func (s *LoadBalancerSync) look(ctx context.Context, round *syncRound) {
	lbs, err := withTimeout(ctx, s.routes.store.ListAllLoadBalancers)
	if err != nil {
		round.fail("list load balancers", err)
		return
	}
	var addresses map[string]string
	var unknown error
	if slices.ContainsFunc(lbs, func(lb domain.LoadBalancer) bool { return lb.Status != domain.LoadBalancerDeleting }) {
		addresses, unknown = withTimeout(ctx, func(ctx context.Context) (map[string]string, error) { return s.routes.vmAddresses(ctx, "") })
		if unknown != nil {
			round.fail("read VM addresses", unknown)
		}
	}
	inGroups(lbs, func(lb domain.LoadBalancer) string { return lb.NetworkID }, func(lb domain.LoadBalancer) {
		round.guard("look at load balancer "+lb.ID, func() {
			if lb.Status == domain.LoadBalancerDeleting {
				_ = round.try("delete load balancer "+lb.ID, func() error { return s.update(ctx, lb) })
				return
			}
			if unknown != nil {
				return
			}
			s.routes.setTargetAddresses(lb, addresses)
			if s.routes.lastApplied(lb.ID).form == appliedForm(withoutStopped(lb)) {
				return
			}
			_ = round.try("apply load balancer "+lb.ID, func() error {
				err := s.update(ctx, lb)
				s.waitedMu.Lock()
				defer s.waitedMu.Unlock()
				if errors.Is(err, errTargetAddressUnknown) {
					s.waited[lb.ID]++
					if readonly.On() {
						return err // or the list would be complete without it
					}
					return nil
				}
				delete(s.waited, lb.ID)
				return err
			})
		})
	})
}

// followContainerTimeout is how long a request that stops or starts a container waits for its load balancers.
const followContainerTimeout = 5 * time.Second

// followContainer writes the load balancers of a container that was just stopped or started, so that they do not wait for the
// next round. That round goes on with one that fails here.
func (s *LoadBalancerSync) followContainer(ctx context.Context, c domain.Container) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), followContainerTimeout)
	defer cancel()
	lbs, err := s.routes.store.ListLoadBalancersOfContainer(ctx, c.ProjectID, c.ID)
	if err != nil {
		log.Printf("list load balancers of container %s: %v", c.ID, err)
		return
	}
	for _, lb := range lbs {
		if lb.Status == domain.LoadBalancerDeleting {
			continue
		}
		if err := s.update(ctx, lb); err != nil {
			log.Printf("apply load balancer %s after a change of container %s: %v", lb.ID, c.ID, err)
		}
	}
}

// update writes or deletes a load balancer under the lock of its VPC, reading it again first: a request may have
// changed or deleted it since the round began.
func (s *LoadBalancerSync) update(ctx context.Context, listed domain.LoadBalancer) (err error) {
	defer crash.Into(&err, "load balancer "+listed.ID)
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.routes.locks.lock(waitCtx, vpcLock(listed.NetworkID))
	if err != nil {
		return fmt.Errorf("wait for the vpc: %w", err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	lb, err := s.routes.store.GetLoadBalancer(ctx, listed.ProjectID, listed.ID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if lb.Status == domain.LoadBalancerDeleting {
		ctx, cancel := context.WithTimeout(ctx, syncDeleteTimeout)
		defer cancel()
		return s.routes.remove(ctx, lb)
	}
	s.waitedMu.Lock()
	waited := s.waited[lb.ID]
	s.waitedMu.Unlock()
	return s.routes.apply(ctx, lb, waited < syncAddressRounds)
}

// failureLog logs a sync loop's failures when they begin, at every syncLogInterval while they go on, and when they
// end.
type failureLog struct {
	loop string
	// logged is when each failure that still goes on was last logged, by what it is about.
	logged map[string]time.Time
}

// log takes the failures of one round, by what they are about.
func (l failureLog) log(failures map[string]error) {
	readonly.Failures(l.loop, failures)
	l.note(failures)
}

// note is log for failures that are not those of everything the loop has to look at.
func (l failureLog) note(failures map[string]error) {
	for what := range l.logged {
		if failures[what] == nil {
			log.Printf("%s: %s: no longer fails", l.loop, what)
			delete(l.logged, what)
		}
	}
	for what, err := range failures {
		l.tell(what, err)
	}
}

func (l failureLog) tell(what string, err error) {
	if last, ok := l.logged[what]; !ok || time.Since(last) >= syncLogInterval {
		log.Printf("%s: %s: %v", l.loop, what, err)
		l.logged[what] = time.Now()
	}
}

// round runs one round of the loop. One that panics has failed, whatever it had done by then, and the next comes at its
// time. The failures it did not get to say anything of are neither over nor new.
func (l failureLog) round(run func()) {
	if err := crash.Call(l.loop, func() error { run(); return nil }); err != nil {
		readonly.Round(l.loop, err)
		l.tell("round", err)
	}
}
