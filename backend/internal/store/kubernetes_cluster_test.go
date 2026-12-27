package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestKubernetesClusterLifecycle(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, private := sgTestVPC(t, db, "k8s", 71)
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "p", "10.71.2.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DeleteSubnet(ctx, "platform", subnet.ID, nil) })
	typeName := func(name string, memory, disk int64) string {
		m, err := db.CreateMachineType(ctx, domain.MachineTypeInput{Name: name + "-" + network.ID, CPU: 2, MemoryBytes: memory, RootDiskBytes: disk})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.DeleteMachineType(ctx, m.ID) })
		return m.ID
	}
	worker, tiny := typeName("worker", 4<<30, 20<<30), typeName("tiny", 1<<30, 20<<30)
	in := domain.KubernetesClusterInput{Name: "prod", Version: "v1.36.0", SubnetID: subnet.ID, MachineTypeID: worker, WorkerCount: 2}
	with := func(change func(in *domain.KubernetesClusterInput)) domain.KubernetesClusterInput {
		out := in
		change(&out)
		return out
	}
	const limit = 1000
	for name, c := range map[string]struct {
		project string
		limit   int
		in      domain.KubernetesClusterInput
		want    error
	}{
		"private subnet":            {"platform", limit, with(func(in *domain.KubernetesClusterInput) { in.SubnetID = private.ID }), ErrKubernetesSubnetPrivate},
		"subnet of another project": {"data", limit, in, ErrNotFound},
		"unknown machine type":      {"platform", limit, with(func(in *domain.KubernetesClusterInput) { in.MachineTypeID = "none" }), ErrMachineTypeNotFound},
		"small machine type":        {"platform", limit, with(func(in *domain.KubernetesClusterInput) { in.MachineTypeID = tiny }), domain.ErrInvalidKubernetesCluster},
		"no room":                   {"platform", 0, in, ErrKubernetesLimit},
	} {
		if _, err := db.CreateKubernetesCluster(ctx, c.project, "10.71.2.250", c.limit, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	k, err := db.CreateKubernetesCluster(ctx, "platform", "10.71.2.250", limit, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteKubernetesCluster(ctx, k.ID) })
	if k.NetworkID != network.ID || k.SubnetName != "p" || k.WorkerSize != (domain.MachineSize{CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 20 << 30}) || k.WorkerCount != 2 || k.Deleting {
		t.Errorf("created %+v", k)
	}
	if _, err := db.CreateKubernetesCluster(ctx, "platform", "10.71.2.249", limit, in); !errors.Is(err, ErrKubernetesNameTaken) {
		t.Errorf("same name: %v", err)
	}
	other := with(func(in *domain.KubernetesClusterInput) { in.Name = "other" })
	if _, err := db.CreateKubernetesCluster(ctx, "platform", "10.71.2.250", limit, other); !errors.Is(err, ErrPrivateIPTaken) {
		t.Errorf("same address: %v", err)
	}
	if _, err := db.CreateContainer(ctx, "platform", "10.71.2.250", containerInput("k8s-"+network.ID, subnet.ID)); !errors.Is(err, ErrPrivateIPTaken) {
		t.Errorf("a container at the address of the API: %v", err)
	}
	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "k8s-"+network.ID, "10.71.2.250", []domain.LoadBalancerListenerInput{{Port: 80, TargetPort: 80}}); !errors.Is(err, ErrLoadBalancerIPTaken) {
		t.Errorf("a load balancer at the address of the API: %v", err)
	}
	if ips, err := db.ListSubnetReservedIPs(ctx, subnet.ID); err != nil || !slices.Contains(ips, "10.71.2.250") {
		t.Errorf("the address is not reserved: %v, %v", ips, err)
	}
	if _, err := db.DeleteSubnet(ctx, "platform", subnet.ID, nil); !errors.Is(err, ErrSubnetHasKubernetes) {
		t.Errorf("delete the subnet: %v", err)
	}

	versions := []string{"v1.37.0", "v1.36.0"}
	if _, err := db.UpgradeKubernetesCluster(ctx, "data", k.ID, "v1.36.0", k.WorkerCount, "v1.37.0", versions); !errors.Is(err, ErrNotFound) {
		t.Errorf("cluster of another project: %v", err)
	}
	if got, err := db.UpgradeKubernetesCluster(ctx, "platform", k.ID, "v1.36.0", k.WorkerCount, "v1.37.0", versions); err != nil || got.Version != "v1.37.0" || time.Since(got.UpgradedAt) > time.Minute || !k.UpgradedAt.IsZero() {
		t.Errorf("upgrade: %+v, %v", got, err)
	}
	if _, err := db.UpgradeKubernetesCluster(ctx, "platform", k.ID, "v1.36.0", k.WorkerCount, "v1.37.0", versions); !errors.Is(err, ErrKubernetesChanged) {
		t.Errorf("the same upgrade at once: %v", err)
	}
	if _, err := db.UpgradeKubernetesCluster(ctx, "platform", k.ID, "v1.37.0", k.WorkerCount, "v1.36.0", versions); !errors.Is(err, domain.ErrInvalidKubernetesCluster) {
		t.Errorf("downgrade: %v", err)
	}
	if got, err := db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.37.0", k.WorkerCount, 0); err != nil || got.WorkerCount != 0 {
		t.Errorf("no workers: %+v, %v", got, err)
	}
	if _, err := db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.36.0", 0, 1); !errors.Is(err, ErrKubernetesChanged) {
		t.Errorf("another version: %v", err)
	}
	if _, err := db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.37.0", 5, 1); !errors.Is(err, ErrKubernetesChanged) {
		t.Errorf("workers of a cluster whose upgrade began: %v", err)
	}
	if _, err := db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.37.0", 0, -1); !errors.Is(err, domain.ErrInvalidKubernetesCluster) {
		t.Errorf("negative workers: %v", err)
	}
	if _, err := db.MarkKubernetesClusterDeleting(ctx, "data", k.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete another project's: %v", err)
	}
	read, err := db.GetKubernetesCluster(ctx, "platform", k.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.ChangeKubernetesWorkers(ctx, read, 2, nil)
	if err != nil || len(got.Workers) != 2 || got.Workers[0].Status != domain.KubernetesWorkerCreating || !strings.HasPrefix(got.Workers[0].ID, k.ID+"-") {
		t.Fatalf("workers: %+v, %v", got.Workers, err)
	}
	first, second := got.Workers[0].ID, got.Workers[1].ID
	ports, err := db.ListAllVMSecurityGroups(ctx)
	if i := slices.IndexFunc(ports, func(v domain.VMSecurityGroups) bool { return v.VM.ID == first }); err != nil || i < 0 || !ports[i].Worker ||
		len(ports[i].Groups) != 0 || ports[i].Subnet.ID != subnet.ID || ports[i].Subnet.NetworkID != network.ID || ports[i].Subnet.NADName == "" {
		t.Errorf("ports of workers: %+v, %v", ports, err)
	}
	for _, err := range []error{
		db.SetKubernetesWorkerNode(ctx, first, true, true), db.SetKubernetesWorkerNode(ctx, first, false, false),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Worked out from what is not so any more: nothing may change, neither what leaves nor what comes.
	older, fewer := read, read
	older.Version = "v1.36.0"
	fewer.WorkerCount++
	for _, stale := range []domain.KubernetesCluster{older, fewer} {
		if _, err := db.ChangeKubernetesWorkers(ctx, stale, 1, []string{first}); !errors.Is(err, ErrKubernetesChanged) {
			t.Errorf("a change from an old state: %v", err)
		}
	}
	if got, err := db.GetKubernetesCluster(ctx, "platform", k.ID); err != nil || len(got.Workers) != 2 || !got.Workers[0].DeletingAt.IsZero() {
		t.Errorf("after refused changes: %+v, %v", got.Workers, err)
	}
	if _, err := db.ChangeKubernetesWorkers(ctx, read, 0, []string{second}); err != nil {
		t.Fatal(err)
	}
	all, err := db.ListAllKubernetesClusters(ctx)
	i := slices.IndexFunc(all, func(c domain.KubernetesCluster) bool { return c.ID == k.ID })
	if err != nil || i < 0 || len(all[i].Workers) != 2 || all[i].Workers[0].Status != domain.KubernetesWorkerNotReady || all[i].Workers[1].Status != domain.KubernetesWorkerDeleting {
		t.Fatalf("workers later: %+v, %v", all, err)
	}
	since := all[i].Workers[1].DeletingAt
	if _, err := db.ChangeKubernetesWorkers(ctx, read, 0, []string{second}); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetKubernetesCluster(ctx, "platform", k.ID); !got.Workers[1].DeletingAt.Equal(since) {
		t.Error("asking again starts the time to leave anew")
	}
	if err := db.DeleteKubernetesCluster(ctx, k.ID); err == nil {
		t.Error("a cluster went before its workers")
	}
	for _, id := range []string{first, second} {
		if err := db.DeleteKubernetesWorker(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if got, err := db.MarkKubernetesClusterDeleting(ctx, "platform", k.ID); err != nil || !got.Deleting {
			t.Errorf("deleting: %+v, %v", got, err)
		}
	}
	if _, err := db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.37.0", 0, 1); !errors.Is(err, ErrKubernetesDeleting) {
		t.Errorf("change while deleting: %v", err)
	}
	if err := db.DeleteKubernetesCluster(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetKubernetesCluster(ctx, "platform", k.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after deleting: %v", err)
	}
}

// A machine type stays while a cluster uses it, also one that is being made. One that is gone all the same, as nothing
// kept it before, leaves the cluster whole: its workers' size is saved with it.
func TestMachineTypeOfAKubernetesCluster(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, _ := sgTestVPC(t, db, "k8stype", 72)
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "p", "10.72.2.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DeleteSubnet(ctx, "platform", subnet.ID, nil) })
	size := domain.MachineSize{CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 20 << 30}
	machineType, err := db.CreateMachineType(ctx, domain.MachineTypeInput{Name: "k8s-" + network.ID, CPU: size.CPU, MemoryBytes: size.MemoryBytes, RootDiskBytes: size.RootDiskBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteMachineType(ctx, machineType.ID) })

	// The creation has read the machine type and waits here for the clusters' table; reading that is still possible.
	hold, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(ctx)
	if _, err := hold.Exec(ctx, `LOCK TABLE kubernetes_clusters IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	waiting := func(n int) {
		t.Helper()
		var got int
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got >= n {
				return
			}
		}
		t.Errorf("%d wait for a lock, want %d", got, n)
	}
	var k domain.KubernetesCluster
	created, deleted := make(chan error, 1), make(chan error, 1)
	go func() {
		var err error
		k, err = db.CreateKubernetesCluster(ctx, "platform", "10.72.2.250", 1000, domain.KubernetesClusterInput{Name: "typed", Version: "v1.36.0", SubnetID: subnet.ID, MachineTypeID: machineType.ID, WorkerCount: 1})
		created <- err
	}()
	waiting(1)
	go func() { deleted <- db.DeleteMachineType(ctx, machineType.ID) }()
	waiting(2)
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteKubernetesCluster(ctx, k.ID) })
	if err := <-deleted; !errors.Is(err, ErrMachineTypeInUse) {
		t.Errorf("deleted while a cluster is made with it: %v", err)
	}

	cpu, name := 4, "renamed-"+network.ID
	if _, err := db.UpdateMachineType(ctx, machineType.ID, domain.MachineTypeUpdate{CPU: &cpu}); !errors.Is(err, ErrMachineTypeInUse) {
		t.Errorf("resized: %v", err)
	}
	if _, err := db.UpdateMachineType(ctx, machineType.ID, domain.MachineTypeUpdate{Name: &name}); err != nil {
		t.Errorf("not renamed: %v", err)
	}
	all, err := db.ListAllMachineTypes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(m domain.MachineType) bool { return m.ID == machineType.ID })
	if i < 0 || all[i].KubernetesClusterCount == nil || *all[i].KubernetesClusterCount != 1 || *all[i].VMCount != 0 {
		t.Errorf("listed at %d of %+v", i, all)
	}
	if _, err := db.MarkKubernetesClusterDeleting(ctx, "platform", k.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteMachineType(ctx, machineType.ID); !errors.Is(err, ErrMachineTypeInUse) {
		t.Errorf("deleted while the cluster goes: %v", err)
	}
	if err := db.DeleteKubernetesCluster(ctx, k.ID); err != nil {
		t.Fatal(err)
	}

	k, err = db.CreateKubernetesCluster(ctx, "platform", "10.72.2.250", 1000, domain.KubernetesClusterInput{Name: "typed", Version: "v1.36.0", SubnetID: subnet.ID, MachineTypeID: machineType.ID, WorkerCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `DELETE FROM machine_types WHERE id = $1`, machineType.ID); err != nil {
		t.Fatal(err)
	}
	if k, err = db.SetKubernetesWorkerCount(ctx, "platform", k.ID, "v1.36.0", 1, 2); err != nil || k.WorkerSize != size {
		t.Errorf("another worker: %+v, %v", k, err)
	}
	if k, err = db.ChangeKubernetesWorkers(ctx, k, 2, nil); err != nil || len(k.Workers) != 2 || k.WorkerSize != size {
		t.Errorf("its workers: %+v, %v", k, err)
	}
	if k, err = db.UpgradeKubernetesCluster(ctx, "platform", k.ID, "v1.36.0", 2, "v1.37.0", []string{"v1.37.0", "v1.36.0"}); err != nil || k.WorkerSize != size {
		t.Errorf("upgrade: %+v, %v", k, err)
	}
	for _, w := range k.Workers {
		if err := db.DeleteKubernetesWorker(ctx, w.ID); err != nil {
			t.Error(err)
		}
	}
	if _, err := db.MarkKubernetesClusterDeleting(ctx, "platform", k.ID); err != nil {
		t.Error(err)
	}
	if err := db.DeleteKubernetesCluster(ctx, k.ID); err != nil {
		t.Error(err)
	}
}
