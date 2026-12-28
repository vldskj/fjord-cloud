package store

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestNameHostVMs(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	usageVM(t, db, "platform", "platform-web", time.Now())
	usageVM(t, db, "data", "data-other", time.Now())
	network, err := db.CreateNetwork(ctx, "data", "hosts", "10.77.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	subnet, err := db.CreateSubnet(ctx, "data", network.ID, "s", "10.77.1.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO kubernetes_clusters (id, project_id, subnet_id, name, version, private_ip, machine_type_id, cpu, memory_bytes, root_disk_bytes, worker_count)
VALUES ('k', 'data', $1, 'shop', 'v1.37.0', '10.77.1.250', 'medium', 2, 1, 1, 1)`, subnet.ID)
	exec(t, db, `INSERT INTO kubernetes_workers (id, cluster_id, version) VALUES ('shop-w1', 'k', 'v1.37.0')`)
	projects, err := db.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	called := map[string]string{}
	for _, p := range projects {
		called[p.ID] = p.Name
	}

	got, err := db.NameHostVMs(ctx, []string{"platform-web", "shop-w1", "gone"})
	want := map[string]domain.HostVM{
		"platform-web": {ID: "platform-web", Name: "platform-web", ProjectID: "platform", ProjectName: called["platform"]},
		"shop-w1":      {ID: "shop-w1", Name: "shop", ProjectID: "data", ProjectName: called["data"], ClusterID: "k"},
	}
	vm := got["platform-web"]
	if vm.CreatedAt == nil || time.Since(*vm.CreatedAt).Abs() > time.Minute {
		t.Errorf("made at %v", vm.CreatedAt)
	}
	vm.CreatedAt = nil
	got["platform-web"] = vm
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %+v %v, want %+v", got, err, want)
	}
}
