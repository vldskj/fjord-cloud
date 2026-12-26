package store

import (
	"reflect"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestListSubnetsInside(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	network, err := db.CreateNetwork(ctx, "platform", "inside-"+sfx, "10.1.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(t.Context(), `DELETE FROM networks WHERE id = $1`, network.ID) })
	var names []string
	for _, s := range []string{"10.1.1.0/24", "10.1.2.0/24"} {
		subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "s"+s[5:6], s, "private", "")
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, subnet.OVNSubnetName)
	}
	expect := func(cidrs ...string) {
		t.Helper()
		got, err := db.ListSubnetsInside(ctx, network.OVNVPCName)
		want := []domain.SubnetInside{{OVNSubnetName: names[0], CIDRs: cidrs}, {OVNSubnetName: names[1], CIDRs: cidrs}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, %v, want %v", got, err, want)
		}
	}
	expect("10.1.1.0/24", "10.1.2.0/24")
	vpcs, err := db.ListVPCsWithSubnets(ctx)
	if err != nil || vpcs[network.ID] != network.OVNVPCName {
		t.Errorf("vpcs: %v, %v", vpcs, err)
	}
}
