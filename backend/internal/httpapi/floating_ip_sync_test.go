package httpapi

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type readyFloatingIPs map[string]bool

func (r readyFloatingIPs) ReadyFloatingIPs(context.Context) (map[string]bool, error) { return r, nil }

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

	unlock, err := locks.lock(context.Background(), network.ID)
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
