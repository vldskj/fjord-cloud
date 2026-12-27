package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// FloatingIPNetworks lists every attached floating IP with its VPC and the VPC's public subnets.
type FloatingIPNetworks func(ctx context.Context) ([]domain.FloatingIPNetwork, error)

// readyFloatingIPReader is the part of NetworkStatusReader the loop needs.
type readyFloatingIPReader interface {
	ReadyFloatingIPs(ctx context.Context) (map[string]bool, error)
}

// FloatingIPSync finishes attaches that do not work: one the API stopped in the middle of, or one the startup sync
// could not write. Without it such an address stays Provisioning until the API starts again or its user detaches
// and attaches it again. A detach that failed halfway leaves the address attached in the database, as the screen
// shows it too, so the loop attaches it again within a minute or two: the cluster then does what the record says,
// and detaching again finishes the detach.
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
}

// floatingIPSyncPerVPC is how long the loop works on one VPC in a round.
const floatingIPSyncPerVPC = 15 * time.Second

func (s *FloatingIPSync) Run(ctx context.Context, every time.Duration) {
	if s == nil || s.list == nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Each VPC has its own time limit.
		var failed error // which round has logged
		if err := crash.Call("floating ip sync", func() error { failed = s.round(ctx); return nil }); err != nil {
			log.Printf("floating ip sync: %v", err)
			failed = err
		}
		readonly.Round("floating ip sync", failed)
	}
}

// round logs what it fails at and returns it.
func (s *FloatingIPSync) round(ctx context.Context) error {
	s.rounds++
	// The first reads have a limit too, so that a cluster or database that does not answer does not stop the loop.
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	ready, err := s.ready.ReadyFloatingIPs(listCtx)
	if err != nil {
		log.Printf("floating ip sync: read the cluster: %v", err)
		return err
	}
	networks, err := s.list(listCtx)
	if err != nil {
		log.Printf("floating ip sync: list: %v", err)
		return err
	}
	var errs []error
	for _, n := range networks {
		if !hasUnready(n, ready) {
			continue
		}
		perVPC := s.perVPC
		if perVPC == 0 {
			perVPC = floatingIPSyncPerVPC
		}
		vpcCtx, cancel := context.WithTimeout(ctx, perVPC)
		if err := s.finish(vpcCtx, n.Network.ID, ready); err != nil {
			errs = append(errs, err)
			log.Printf("floating ip sync: vpc %s: %v", n.Network.ID, err)
		}
		cancel()
	}
	return errors.Join(errs...)
}

func hasUnready(n domain.FloatingIPNetwork, ready map[string]bool) bool {
	for _, f := range n.FloatingIPs {
		if f.Target != nil && !ready[f.Target.OVNName] {
			return true
		}
	}
	return false
}

// finish attaches the VPC's addresses that do not work. It reads them again under the VPC's lock: a detach takes it
// too, and between the two reads it may have taken one away, which must not be made again.
func (s *FloatingIPSync) finish(ctx context.Context, networkID string, ready map[string]bool) (err error) {
	defer crash.Into(&err, "floating ip sync "+networkID)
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
			if f.Target == nil || ready[f.Target.OVNName] {
				continue
			}
			if err := s.network.AttachFloatingIP(ctx, n.Network.OVNVPCName, f, n.PublicSubnets); err != nil {
				errs = append(errs, fmt.Errorf("attach %s: %w", f.Address, err))
			}
		}
	}
	return errors.Join(errs...)
}
