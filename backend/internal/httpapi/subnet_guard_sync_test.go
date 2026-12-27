package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func (s *fakeCatalogStore) ListVPCsWithSubnets(context.Context) (map[string]string, error) {
	out := map[string]string{}
	for _, subnet := range s.subnets {
		out[subnet.NetworkID] = "ovn-" + subnet.NetworkID
	}
	return out, nil
}

// The subnets that stay are written once the database no longer has the one that goes.
func TestSubnetGuardsAreWrittenAfterASubnetIsGone(t *testing.T) {
	network := domain.Network{ID: "vpc", ProjectID: "platform", OVNVPCName: "ovn-vpc"}
	for name, request := range map[string]func(store *fakeCatalogStore, np *failingSubnetProvisioner) (int, *http.Request){
		"deleted": func(store *fakeCatalogStore, _ *failingSubnetProvisioner) (int, *http.Request) {
			store.subnets = append(store.subnets, domain.Subnet{ID: "b", Name: "b", ProjectID: "platform", NetworkID: "vpc", Type: "private"})
			return http.StatusNoContent, httptest.NewRequest(http.MethodDelete, "/api/v1/projects/platform/networks/vpc/subnets/b", nil)
		},
		"not created": func(_ *fakeCatalogStore, np *failingSubnetProvisioner) (int, *http.Request) {
			np.failName = "b"
			return http.StatusBadGateway, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/networks/vpc/subnets", strings.NewReader(`{"name":"b","cidr":"10.1.2.0/24"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCatalogStore{networks: []domain.Network{network}, subnets: []domain.Subnet{{ID: "a", Name: "a", ProjectID: "platform", NetworkID: "vpc", Type: "private"}}}
			np := &failingSubnetProvisioner{}
			want, r := request(store, np)
			var left []string
			np.onSubnetGuards = func(vpc string) error {
				left = append(left, vpc)
				for _, s := range store.subnets {
					left = append(left, s.ID)
				}
				return errors.New("down") // which is no reason to say the subnet is still there
			}
			rec := httptest.NewRecorder()
			NewRouterWithDependencies(Dependencies{Version: "test", Store: store, NetworkProvisioner: np}).ServeHTTP(rec, r)
			if rec.Code != want || !reflect.DeepEqual(left, []string{"ovn-vpc", "a"}) {
				t.Errorf("%d %s, wrote %v", rec.Code, rec.Body, left)
			}
		})
	}
}

func TestSubnetGuardSync(t *testing.T) {
	store := &fakeCatalogStore{subnets: []domain.Subnet{{ID: "a", NetworkID: "v1"}, {ID: "b", NetworkID: "v2"}}}
	np := &recordingNetworkProvisioner{}
	_, _, _, _, _, _, loop, _, _ := NewRouterWithSyncs(Dependencies{Version: "test", Store: store, NetworkProvisioner: np})
	var synced []string
	np.onSubnetGuards = func(vpc string) error {
		synced = append(synced, vpc)
		// No request may change the VPC between reading its subnets and writing them.
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		if unlock, err := loop.locks.lock(ctx, vpcLock(vpc[len("ovn-"):])); err == nil {
			unlock()
			t.Errorf("%s is not locked", vpc)
		}
		return errors.New("down")
	}
	loop.round(context.Background())
	slices.Sort(synced)
	if !reflect.DeepEqual(synced, []string{"ovn-v1", "ovn-v2"}) {
		t.Errorf("synced %v", synced)
	}
	if len(loop.failures.logged) != 2 {
		t.Errorf("logged %v", loop.failures.logged)
	}
}
