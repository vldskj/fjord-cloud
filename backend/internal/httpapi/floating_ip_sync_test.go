package httpapi

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type readyFloatingIPs map[string]bool

func (r readyFloatingIPs) ReadyFloatingIPs(context.Context) (map[string]bool, error) { return r, nil }

func (r readyFloatingIPs) FloatingIPsToRoute(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}

// routableFloatingIPs has none that work, and some that only lack their route.
type routableFloatingIPs struct {
	readyFloatingIPs
	toRoute map[string]bool
}

func (r routableFloatingIPs) FloatingIPsToRoute(context.Context) (map[string]bool, error) {
	return r.toRoute, nil
}

// Between the rounds for all that do not work, the loop only routes those whose gateway is ready now.
func TestFloatingIPSyncRoutesWhatIsReady(t *testing.T) {
	fip := func(id, ip string) domain.FloatingIP {
		return domain.FloatingIP{ID: id, Target: &domain.FloatingIPTarget{OVNName: "fjord-" + id, PrivateIP: ip, NetworkID: "app"}}
	}
	lists := 0
	list := func(context.Context) ([]domain.FloatingIPNetwork, error) {
		lists++
		return []domain.FloatingIPNetwork{{Network: domain.Network{ID: "app", OVNVPCName: "vpc-app"}, PublicSubnets: []domain.Subnet{{ID: "app-a"}},
			FloatingIPs: []domain.FloatingIP{fip("fip-1", "10.0.0.1"), fip("fip-2", "10.0.0.2")}}}, nil
	}
	np := &recordingNetworkProvisioner{}
	s := &FloatingIPSync{list: list, ready: routableFloatingIPs{toRoute: map[string]bool{}}, network: np, locks: &vpcLocks{}}
	s.route(context.Background())
	if lists != 0 || len(np.floatingIPCalls) != 0 {
		t.Fatalf("nothing to route: listed %d times, calls %v", lists, np.floatingIPCalls)
	}
	s.ready = routableFloatingIPs{toRoute: map[string]bool{"fjord-fip-2": true}}
	s.route(context.Background())
	if want := []string{"attach 10.0.0.2 vpc-app app-a"}; !reflect.DeepEqual(np.floatingIPCalls, want) {
		t.Fatalf("calls %v, want %v", np.floatingIPCalls, want)
	}
}

// An attach the API did not finish, as when it stopped meanwhile, is finished by the loop, under the lock of its
// VPC so that it never makes again what a detach just took away. What works is left alone.
func TestFloatingIPSyncFinishesAttachesThatDoNotWork(t *testing.T) {
	network := domain.Network{ID: "platform-app", OVNVPCName: "fjord-vpc-app"}
	public := []domain.Subnet{{ID: "platform-app-a"}}
	attached := func(id, ip string) domain.FloatingIP {
		return domain.FloatingIP{ID: id, Target: &domain.FloatingIPTarget{OVNName: "fjord-" + id, PrivateIP: ip, NetworkID: network.ID}}
	}
	lists := 0
	list := func(context.Context) ([]domain.FloatingIPNetwork, error) {
		lists++
		return []domain.FloatingIPNetwork{{Network: network, PublicSubnets: public,
			FloatingIPs: []domain.FloatingIP{attached("fip-1", "10.20.1.5"), attached("fip-2", "10.20.1.6")}}}, nil
	}
	np := &recordingNetworkProvisioner{}
	locks := &vpcLocks{}
	s := &FloatingIPSync{list: list, ready: readyFloatingIPs{"fjord-fip-1": true}, network: np, locks: locks}

	unlock, err := locks.lock(context.Background(), vpcLock(network.ID))
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	s.round(short)
	cancel()
	if len(np.floatingIPCalls) != 0 {
		t.Fatalf("attached without the vpc lock: %v", np.floatingIPCalls)
	}
	unlock()

	lists = 0
	s.round(context.Background())
	if want := []string{"attach 10.20.1.6 fjord-vpc-app platform-app-a"}; !reflect.DeepEqual(np.floatingIPCalls, want) {
		t.Fatalf("calls %v, want %v", np.floatingIPCalls, want)
	}
	if lists != 2 {
		t.Fatalf("listed %d times: it must list again under the lock", lists)
	}
}

// stuckAttach never finishes an attach in one VPC until its context ends.
type stuckAttach struct {
	recordingNetworkProvisioner
	stuck string
	mu    sync.Mutex
}

func (p *stuckAttach) AttachFloatingIP(ctx context.Context, vpc string, f domain.FloatingIP, public []domain.Subnet) error {
	if vpc == p.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recordingNetworkProvisioner.AttachFloatingIP(ctx, vpc, f, public)
}

// A VPC whose attach hangs has its own time: the VPCs after it are still finished in the same round.
func TestFloatingIPSyncGivesEachVPCItsOwnTime(t *testing.T) {
	vpc := func(id string) domain.FloatingIPNetwork {
		return domain.FloatingIPNetwork{Network: domain.Network{ID: id, OVNVPCName: "vpc-" + id}, PublicSubnets: []domain.Subnet{{ID: id + "-a"}},
			FloatingIPs: []domain.FloatingIP{{ID: "fip-" + id, Target: &domain.FloatingIPTarget{OVNName: "fjord-fip-" + id, PrivateIP: "10.0.0." + id, NetworkID: id}}}}
	}
	list := func(context.Context) ([]domain.FloatingIPNetwork, error) {
		return []domain.FloatingIPNetwork{vpc("1"), vpc("2")}, nil
	}
	np := &stuckAttach{stuck: "vpc-1"}
	s := &FloatingIPSync{list: list, ready: readyFloatingIPs{}, network: np, locks: &vpcLocks{}, perVPC: 100 * time.Millisecond}
	s.round(context.Background())
	if want := []string{"attach 10.0.0.2 vpc-2 2-a"}; !reflect.DeepEqual(np.floatingIPCalls, want) {
		t.Fatalf("calls %v, want %v", np.floatingIPCalls, want)
	}
}

// stuckAddress never finishes the attach of one address until its context ends.
type stuckAddress struct {
	recordingNetworkProvisioner
	stuck string
}

func (p *stuckAddress) AttachFloatingIP(ctx context.Context, vpc string, f domain.FloatingIP, public []domain.Subnet) error {
	if f.Target.PrivateIP == p.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err() // as the cluster client does
	}
	return p.recordingNetworkProvisioner.AttachFloatingIP(ctx, vpc, f, public)
}

// An address whose attach hangs does not keep the VPC's other addresses waiting round after round: each round
// starts one further on.
func TestFloatingIPSyncStartsEachRoundFurtherOn(t *testing.T) {
	fip := func(id, ip string) domain.FloatingIP {
		return domain.FloatingIP{ID: id, Target: &domain.FloatingIPTarget{OVNName: "fjord-" + id, PrivateIP: ip, NetworkID: "app"}}
	}
	list := func(context.Context) ([]domain.FloatingIPNetwork, error) {
		return []domain.FloatingIPNetwork{{Network: domain.Network{ID: "app", OVNVPCName: "vpc-app"}, PublicSubnets: []domain.Subnet{{ID: "app-a"}},
			FloatingIPs: []domain.FloatingIP{fip("fip-1", "10.0.0.1"), fip("fip-2", "10.0.0.2")}}}, nil
	}
	np := &stuckAddress{stuck: "10.0.0.1"}
	s := &FloatingIPSync{list: list, ready: readyFloatingIPs{}, network: np, locks: &vpcLocks{}, perVPC: 50 * time.Millisecond}
	s.round(context.Background())
	s.round(context.Background())
	if want := []string{"attach 10.0.0.2 vpc-app app-a"}; !reflect.DeepEqual(np.floatingIPCalls, want) {
		t.Fatalf("calls %v, want %v", np.floatingIPCalls, want)
	}
}
