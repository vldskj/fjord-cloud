package httpapi

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// SubnetGuardSync keeps what the subnets of every VPC may reach as it should be: for subnets from before there was a
// limit, for ranges that changed, and after a write that failed.
type SubnetGuardSync struct {
	store       Store
	provisioner NetworkProvisioner
	locks       *vpcLocks
	failures    failureLog
}

// Run syncs once and then at every interval until ctx ends.
func (s *SubnetGuardSync) Run(ctx context.Context, every time.Duration) {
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

func (s *SubnetGuardSync) round(ctx context.Context) {
	failures := map[string]error{}
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	if err := crash.Call("guard the vpcs", func() error { return s.provisioner.SyncNetworkGuards(listCtx) }); err != nil {
		failures["guard the vpcs"] = err
	}
	vpcs, err := s.store.ListVPCsWithSubnets(listCtx)
	if err != nil {
		failures["list vpcs"] = err
	}
	for id, ovnName := range vpcs {
		if err := s.sync(ctx, id, ovnName); err != nil {
			failures["guard the subnets of "+id] = err
		}
	}
	s.failures.log(failures)
}

func (s *SubnetGuardSync) sync(ctx context.Context, networkID, ovnVPCName string) (err error) {
	defer crash.Into(&err, "subnet guard "+networkID)
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.locks.lock(waitCtx, vpcLock(networkID))
	if err != nil {
		return fmt.Errorf("wait for the vpc: %w", err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	return s.provisioner.SyncSubnetGuards(ctx, ovnVPCName)
}

// closeToGoneSubnet writes the subnets a VPC has left after one is gone, which are open to its range until then. The
// caller holds the VPC lock. If it fails, SubnetGuardSync does it later.
func closeToGoneSubnet(ctx context.Context, provisioner NetworkProvisioner, network domain.Network) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	if err := provisioner.SyncSubnetGuards(ctx, network.OVNVPCName); err != nil {
		log.Printf("guard the subnets left in %s: %v", network.ID, err)
	}
}
