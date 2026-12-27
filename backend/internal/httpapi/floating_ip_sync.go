package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// FloatingIPNetworks lists every attached floating IP with its VPC and the VPC's public subnets.
type FloatingIPNetworks func(ctx context.Context) ([]domain.FloatingIPNetwork, error)

// readyFloatingIPReader is the part of NetworkStatusReader the loop needs.
type readyFloatingIPReader interface {
	ReadyFloatingIPs(ctx context.Context) (map[string]bool, error)
	FloatingIPsToRoute(ctx context.Context) (map[string]bool, error)
}

// FloatingIPSync finishes attaches that do not work: one the API stopped in the middle of, or one the startup sync
// could not write. Without it such an address stays Provisioning until the API starts again or its user detaches
// and attaches it again. A detach that failed halfway leaves the address attached in the database, as the screen
// shows it too, so the loop attaches it again within a minute or two: the cluster then does what the record says,
// and detaching again finishes the detach.
//
// An address whose gateway has just become ready gets its route within routeEvery, as its user waits for it.
type FloatingIPSync struct {
	list    FloatingIPNetworks
	ready   readyFloatingIPReader
	network NetworkProvisioner
	locks   *vpcLocks // of VPCs
	// perVPC bounds the work on one VPC, waiting for its lock included, so that one whose cluster objects do not
	// answer neither holds the rest up nor keeps its lock most of the time. Zero means floatingIPSyncPerVPC.
	perVPC time.Duration
	// rounds counts the rounds, so that each starts a VPC's addresses one further on than the last: one whose
	// attach hangs then uses up the VPC's time only every so often, not every round.
	rounds int
	// routeErr is how the last route ended.
	routeErr error
}

// floatingIPSyncPerVPC is how long the loop works on one VPC in a round.
const floatingIPSyncPerVPC = 15 * time.Second

func (s *FloatingIPSync) Run(ctx context.Context, every, routeEvery time.Duration) {
	if s == nil || s.list == nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	routes := time.NewTicker(routeEvery)
	defer routes.Stop()
	for { // each VPC has its own time limit
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.round(ctx)
		case <-routes.C:
			s.route(ctx)
		}
	}
}

// route attaches again what lacks only its route.
func (s *FloatingIPSync) route(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	toRoute, err := s.ready.FloatingIPsToRoute(readCtx)
	if err == nil && len(toRoute) > 0 {
		err = s.attach(ctx, readCtx, func(name string) bool { return toRoute[name] })
	}
	if err != nil && s.routeErr == nil {
		log.Printf("floating ip sync: route: %v", err) // the round tells of what goes on
	}
	s.routeErr = err
}

func (s *FloatingIPSync) round(ctx context.Context) {
	s.rounds++
	var errs []error
	defer func() { readonly.Round("floating ip sync", errors.Join(errs...)) }()
	// The first reads have a limit too, so that a cluster or database that does not answer does not stop the loop.
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	ready, err := s.ready.ReadyFloatingIPs(listCtx)
	if err != nil {
		errs = append(errs, err)
		log.Printf("floating ip sync: read the cluster: %v", err)
		return
	}
	if err := s.attach(ctx, listCtx, func(name string) bool { return !ready[name] }); err != nil {
		errs = append(errs, err)
		log.Printf("floating ip sync: %v", err)
	}
}

// attach attaches the addresses whose cluster names are due.
func (s *FloatingIPSync) attach(ctx, listCtx context.Context, due func(name string) bool) error {
	networks, err := s.list(listCtx)
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	var errs []error
	for _, n := range networks {
		if !slices.ContainsFunc(n.FloatingIPs, func(f domain.FloatingIP) bool { return f.Target != nil && due(f.Target.OVNName) }) {
			continue
		}
		perVPC := s.perVPC
		if perVPC == 0 {
			perVPC = floatingIPSyncPerVPC
		}
		vpcCtx, cancel := context.WithTimeout(ctx, perVPC)
		if err := s.finish(vpcCtx, n.Network.ID, due); err != nil {
			errs = append(errs, fmt.Errorf("vpc %s: %w", n.Network.ID, err))
		}
		cancel()
	}
	return errors.Join(errs...)
}

// finish attaches the VPC's addresses that are due. It reads them again under the VPC's lock: a detach takes it
// too, and between the two reads it may have taken one away, which must not be made again.
func (s *FloatingIPSync) finish(ctx context.Context, networkID string, due func(name string) bool) error {
	unlock, err := s.locks.lock(ctx, vpcLock(networkID))
	if err != nil {
		return err
	}
	defer unlock()
	networks, err := s.list(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range networks {
		if n.Network.ID != networkID {
			continue
		}
		for i := range n.FloatingIPs {
			f := n.FloatingIPs[(i+s.rounds)%len(n.FloatingIPs)]
			if f.Target == nil || !due(f.Target.OVNName) {
				continue
			}
			if err := s.network.AttachFloatingIP(ctx, n.Network.OVNVPCName, f, n.PublicSubnets); err != nil {
				errs = append(errs, fmt.Errorf("attach %s: %w", f.Address, err))
			}
		}
	}
	return errors.Join(errs...)
}
