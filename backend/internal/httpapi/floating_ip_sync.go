package httpapi

import (
	"context"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// FloatingIPNetworks lists every attached floating IP with its VPC and the VPC's public subnets.
type FloatingIPNetworks func(ctx context.Context) ([]domain.FloatingIPNetwork, error)

// readyFloatingIPReader is the part of NetworkStatusReader the loop needs.
type readyFloatingIPReader interface {
	ReadyFloatingIPs(ctx context.Context) (map[string]bool, error)
}

// FloatingIPSync finishes attaches that do not work: one the API stopped in the middle of, or one the startup sync
// could not write. Without it such an address stays Provisioning until the API starts again or its user detaches
// and attaches it again.
type FloatingIPSync struct {
	list    FloatingIPNetworks
	ready   readyFloatingIPReader
	network NetworkProvisioner
	locks   *vpcLocks // of VPCs
}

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
		roundCtx, cancel := context.WithTimeout(ctx, every)
		s.round(roundCtx)
		cancel()
	}
}

func (s *FloatingIPSync) round(ctx context.Context) {
	ready, err := s.ready.ReadyFloatingIPs(ctx)
	if err != nil {
		log.Printf("floating ip sync: read the cluster: %v", err)
		return
	}
	networks, err := s.list(ctx)
	if err != nil {
		log.Printf("floating ip sync: list: %v", err)
		return
	}
	for _, n := range networks {
		if !hasUnready(n, ready) {
			continue
		}
		if err := s.finish(ctx, n.Network.ID, ready); err != nil {
			log.Printf("floating ip sync: vpc %s: %v", n.Network.ID, err)
		}
	}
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
func (s *FloatingIPSync) finish(ctx context.Context, networkID string, ready map[string]bool) error {
	unlock, err := s.locks.lock(ctx, networkID)
	if err != nil {
		return err
	}
	defer unlock()
	networks, err := s.list(ctx)
	if err != nil {
		return err
	}
	for _, n := range networks {
		if n.Network.ID != networkID {
			continue
		}
		for _, f := range n.FloatingIPs {
			if f.Target == nil || ready[f.Target.OVNName] {
				continue
			}
			if err := s.network.AttachFloatingIP(ctx, n.Network.OVNVPCName, f, n.PublicSubnets); err != nil {
				log.Printf("floating ip sync: attach %s: %v", f.Address, err)
			}
		}
	}
	return nil
}
