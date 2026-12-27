package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type limits = domain.ProjectAmounts

func setQuota(t *testing.T, db *Postgres, quota limits) {
	t.Helper()
	if p, err := db.UpdateProject(context.Background(), "web", nil, nil, quota); err != nil || len(p.Quota) != len(quota) {
		t.Fatalf("%+v %v", p, err)
	}
}

func wantExcess(t *testing.T, what string, err error, want ...domain.QuotaExcess) {
	t.Helper()
	var quota *QuotaError
	if !errors.As(err, &quota) || fmt.Sprint(quota.Exceeded) != fmt.Sprint(want) {
		t.Errorf("%s: %v, want %v", what, err, want)
	}
}

// quotaDB has the project web with a VPC, a public subnet and a machine type of 2 vCPU, 4 GiB and 20 GiB.
func quotaDB(t *testing.T) (db *Postgres, subnetID, machineType string) {
	t.Helper()
	db, ctx := accountDB(t), context.Background()
	if _, err := db.CreateProject(ctx, "web", "Web", ""); err != nil {
		t.Fatal(err)
	}
	network, err := db.CreateNetwork(ctx, "web", "n", "10.0.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	subnet, err := db.CreateSubnet(ctx, "web", network.ID, "a", "10.0.0.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := db.CreateMachineType(ctx, domain.MachineTypeInput{Name: "m", CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 20 << 30})
	if err != nil {
		t.Fatal(err)
	}
	return db, subnet.ID, m.ID
}

var someIPs = []domain.IPRange{{First: netip.MustParseAddr("192.0.2.1"), Last: netip.MustParseAddr("192.0.2.200")}}

func TestQuotaRefusesEachKind(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	const gib = int64(1) << 30
	size := 3 * gib
	vm := func(name string) error {
		_, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: name, ImageID: "platform-cirros", MachineTypeID: machineType})
		return err
	}
	ip := 10
	volume := domain.Volume{ID: "d", Name: "d", SizeBytes: 5 * gib}
	kinds := []struct {
		what   string
		create func(name string) error
		takes  limits
	}{
		{"vm", vm, limits{"cpuMillis": 2000, "memoryBytes": 4 * gib, "diskBytes": 20 * gib, "vms": 1}},
		{"volume", func(name string) error {
			_, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: name, SizeGiB: 7})
			return err
		}, limits{"diskBytes": 7 * gib}},
		{"volume from a snapshot", func(name string) error {
			_, err := db.CreateVolumeFromSnapshot(ctx, "web", "from-"+name, domain.Snapshot{ID: "s", SizeBytes: 6 * gib})
			return err
		}, limits{"diskBytes": 6 * gib}},
		{"snapshot", func(name string) error { _, err := db.CreateSnapshot(ctx, "web", name, volume); return err },
			limits{"snapshots": 1, "snapshotBytes": 5 * gib}},
		{"root disk snapshot", func(name string) error {
			_, err := db.CreateRootDiskSnapshot(ctx, "web", "root-"+name, domain.VirtualMachine{ID: "web-a", Name: "a", RootDiskBytes: 20 * gib})
			return err
		}, limits{"snapshots": 1, "snapshotBytes": 20 * gib}},
		{"image from a url", func(name string) error {
			_, err := db.CreateImage(ctx, "web", domain.CreateImageInput{Name: "url-" + name, OSType: "linux", SourceURL: "https://example.com/a.qcow2", Cache: true, VirtualSizeBytes: &size})
			return err
		}, limits{"imageBytes": 4 * gib}},
		{"uploaded image", func(name string) error {
			web := "web"
			_, err := db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: "up-" + name, OSType: "linux", FileName: "a", VirtualSizeBytes: size})
			return err
		}, limits{"imageBytes": 4 * gib}},
		{"image from a snapshot", func(name string) error {
			_, err := db.CreateSnapshotImage(ctx, "web", domain.CreateSnapshotImageInput{Name: "snap-" + name, OSType: "linux", Snapshot: domain.Snapshot{ID: "s", Name: "s", SizeBytes: size}})
			return err
		}, limits{"imageBytes": size}},
		{"container", func(name string) error {
			ip++
			_, err := db.CreateContainer(ctx, "web", fmt.Sprintf("10.0.0.%d", ip), domain.ContainerInput{Name: name, SubnetID: subnetID, Image: "nginx", CPUMillis: 500, MemoryBytes: 512 << 20, RestartPolicy: "always"})
			return err
		}, limits{"cpuMillis": 500, "memoryBytes": 512 << 20, "containers": 1}},
		{"floating ip", func(string) error { _, err := db.AllocateFloatingIP(ctx, "web", someIPs); return err }, limits{"floatingIps": 1}},
		{"kubernetes cluster", func(name string) error {
			ip++
			_, err := db.CreateKubernetesCluster(ctx, "web", fmt.Sprintf("10.0.0.%d", ip), 100, domain.KubernetesClusterInput{Name: name, Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 3})
			return err
		}, limits{"cpuMillis": 6000, "memoryBytes": 12 * gib, "diskBytes": 60 * gib, "kubernetesClusters": 1, "kubernetesWorkers": 3}},
	}
	for _, k := range kinds {
		setQuota(t, db, limits{})
		before, err := db.GetProjectUsage(ctx, "web")
		if err != nil {
			t.Fatal(err)
		}
		if err := k.create("a"); err != nil {
			t.Fatalf("%s without a limit: %v", k.what, err)
		}
		after, err := db.GetProjectUsage(ctx, "web")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range domain.QuotaResources {
			if took := after.Usage[r] - before.Usage[r]; took != k.takes[r] {
				t.Errorf("%s takes %d %s, want %d", k.what, took, r, k.takes[r])
			}
			if k.takes[r] == 0 {
				continue
			}
			limit := after.Usage[r] + k.takes[r] - 1
			setQuota(t, db, limits{r: limit})
			wantExcess(t, k.what, k.create("b"), domain.QuotaExcess{Resource: r, Requested: k.takes[r], Used: after.Usage[r], Limit: limit})
		}
		if now, err := db.GetProjectUsage(ctx, "web"); err != nil || fmt.Sprint(now.Usage) != fmt.Sprint(after.Usage) {
			t.Errorf("%s: a refusal left %v, was %v, %v", k.what, now.Usage, after.Usage, err)
		}
		// Just enough of what it takes, and none left of the rest.
		quota := limits{}
		for _, r := range domain.QuotaResources {
			quota[r] = after.Usage[r] + k.takes[r]
			if k.takes[r] == 0 {
				quota[r] = 0
			}
		}
		setQuota(t, db, quota)
		if err := k.create("b"); err != nil {
			t.Errorf("%s that just fits: %v", k.what, err)
		}
	}
	// A public image and an image that is only a link take nothing.
	setQuota(t, db, limits{"imageBytes": 0})
	if _, err := db.CreateImage(ctx, "web", domain.CreateImageInput{Name: "link", OSType: "linux", SourceURL: "https://example.com/a.img"}); err != nil {
		t.Errorf("link: %v", err)
	}
	if _, err := db.CreatePublicImage(ctx, domain.CreateImageInput{Name: "all", OSType: "linux", SourceURL: "https://example.com/a.qcow2", Cache: true, VirtualSizeBytes: &size}); err != nil {
		t.Errorf("public image: %v", err)
	}
}

func TestQuotaAtOnce(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	setQuota(t, db, limits{"diskBytes": 10 << 30})
	var wg sync.WaitGroup
	errs := make([]error, 30)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: fmt.Sprintf("d%d", i), SizeGiB: 3})
		})
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		if err == nil {
			made++
			continue
		}
		wantExcess(t, "one too many", err, domain.QuotaExcess{Resource: "diskBytes", Requested: 3 << 30, Used: 9 << 30, Limit: 10 << 30})
	}
	if u, err := db.GetProjectUsage(ctx, "web"); err != nil || made != 3 || u.Usage["diskBytes"] != 9<<30 {
		t.Errorf("%d made, %v %v", made, u, err)
	}
}

func TestQuotaOverAlready(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	k, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.9", 100, domain.KubernetesClusterInput{Name: "k", Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 3})
	if err != nil {
		t.Fatal(err)
	}
	addWorkers(t, db, k, 5) // two that cannot go
	v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: "d", SizeGiB: 1})
	if err != nil {
		t.Fatal(err)
	}
	setQuota(t, db, limits{"kubernetesWorkers": 2, "diskBytes": 0, "vms": 1})
	if _, err := db.SetKubernetesWorkerCount(ctx, "web", k.ID, k.Version, 3, 6); err == nil {
		t.Error("more workers over the limit")
	}
	if k, err = db.SetKubernetesWorkerCount(ctx, "web", k.ID, k.Version, 3, 1); err != nil || k.WorkerCount != 1 {
		t.Errorf("fewer workers: %+v %v", k, err)
	}
	addWorkers(t, db, k, 1) // the sync loop is not held up
	if err := db.DeleteVolume(ctx, "web", v.ID, func(domain.Volume) error { return nil }); err != nil {
		t.Errorf("delete: %v", err)
	}
	if _, err := db.CreateSnapshot(ctx, "web", "s", v); err != nil {
		t.Errorf("something else: %v", err)
	}
}

func TestQuotaOfUpgrade(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	k, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.9", 100, domain.KubernetesClusterInput{Name: "k", Version: "v1.35.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	workers := func(want int64) {
		t.Helper()
		if u, err := db.GetProjectUsage(ctx, "web"); err != nil || u.Usage["kubernetesWorkers"] != want || u.Usage["cpuMillis"] != want*2000 {
			t.Errorf("%v %v, want %d workers", u.Usage, err, want)
		}
	}
	addWorkers(t, db, k, 1)
	addWorkers(t, db, k, 1)
	workers(2)
	upgrade := func() error {
		_, err := db.UpgradeKubernetesCluster(ctx, "web", k.ID, "v1.35.0", 2, "v1.36.0", []string{"v1.36.0", "v1.35.0"})
		return err
	}
	setQuota(t, db, limits{"kubernetesWorkers": 2})
	wantExcess(t, "upgrade", upgrade(), domain.QuotaExcess{Resource: "kubernetesWorkers", Requested: 1, Used: 2, Limit: 2})
	setQuota(t, db, limits{"kubernetesWorkers": 3})
	if err := upgrade(); err != nil {
		t.Fatal(err)
	}
	workers(3)
	addWorkers(t, db, k, 1)
	workers(3)
	exec(t, db, `UPDATE kubernetes_workers SET deleting_at = now() WHERE id = (SELECT min(id) FROM kubernetes_workers WHERE version = 'v1.35.0')`)
	workers(3) // it leaves before the next one comes
	exec(t, db, `UPDATE kubernetes_workers SET deleting_at = now() - interval '10 minutes' WHERE deleting_at IS NOT NULL`)
	workers(4) // it still has not left, and the next one comes beside it
	exec(t, db, `DELETE FROM kubernetes_workers WHERE version = 'v1.35.0'`)
	workers(2)
}

func TestQuotaOfReplacedWorkers(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	k, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.9", 100, domain.KubernetesClusterInput{Name: "k", Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	k = addWorkers(t, db, k, 2)
	good, bad := k.Workers[0].ID, k.Workers[1].ID
	replace := func(id string, replacing bool) error {
		t.Helper()
		read, err := db.GetKubernetesCluster(ctx, "web", k.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.SetKubernetesWorkerReplacing(ctx, read, id, replacing)
		return err
	}
	workers := func(want int64) {
		t.Helper()
		if u, err := db.GetProjectUsage(ctx, "web"); err != nil || u.Usage["kubernetesWorkers"] != want {
			t.Errorf("%v %v, want %d workers", u.Usage, err, want)
		}
	}
	if err := replace(good, true); !errors.Is(err, ErrKubernetesWorkerCreating) {
		t.Errorf("one that has yet to join: %v", err)
	}
	if err := errors.Join(db.SetKubernetesWorkerNode(ctx, good, true, true), db.SetKubernetesWorkerNode(ctx, bad, true, false)); err != nil {
		t.Fatal(err)
	}
	setQuota(t, db, limits{"kubernetesWorkers": 2})
	wantExcess(t, "a ready one", replace(good, true), domain.QuotaExcess{Resource: "kubernetesWorkers", Requested: 1, Used: 2, Limit: 2})
	if err := replace(bad, true); err != nil {
		t.Errorf("one that is not ready, without room: %v", err)
	}
	workers(2)
	setQuota(t, db, limits{"kubernetesWorkers": 3})
	if err := errors.Join(replace(good, true), replace(good, true)); err != nil {
		t.Errorf("with room, twice: %v", err)
	}
	workers(3)
	setQuota(t, db, limits{"kubernetesWorkers": 1})
	stale, err := db.GetKubernetesCluster(ctx, "web", k.ID)
	if err != nil || !stale.Workers[0].Replacing || !stale.Workers[1].Replacing {
		t.Fatalf("%+v, %v", stale.Workers, err)
	}
	if err := errors.Join(replace(good, false), replace(bad, false)); err != nil {
		t.Errorf("not after all, over the limit: %v", err)
	}
	workers(2)
	if _, err := db.ChangeKubernetesWorkers(ctx, stale, 0, []string{good}); !errors.Is(err, ErrKubernetesChanged) {
		t.Errorf("replaced although it no longer is to be: %v", err)
	}
	if err := replace("nope", true); !errors.Is(err, ErrKubernetesWorkerNotFound) {
		t.Errorf("no such worker: %v", err)
	}
	exec(t, db, `UPDATE kubernetes_workers SET deleting_at = now()`)
	if err := replace(good, false); !errors.Is(err, ErrKubernetesWorkerLeaving) {
		t.Errorf("one that goes: %v", err)
	}
	stale.Version = "v1.35.0"
	if _, err := db.SetKubernetesWorkerReplacing(ctx, stale, bad, true); !errors.Is(err, ErrKubernetesChanged) {
		t.Errorf("an upgrade came first: %v", err)
	}
}

func TestVirtualMachineQuotaWithVolumes(t *testing.T) {
	db, _, machineType := quotaDB(t)
	in := domain.CreateVirtualMachineInput{Name: "a", ImageID: "platform-cirros", MachineTypeID: machineType}
	check := func(gib int) error {
		return db.CheckVirtualMachineQuota(context.Background(), "web", in, []domain.CreateVolumeInput{{Name: "d", SizeGiB: gib}})
	}
	if err := check(500); err != nil {
		t.Errorf("without limits: %v", err)
	}
	setQuota(t, db, limits{"diskBytes": 30 << 30, "vms": 0})
	wantExcess(t, "both", check(11), domain.QuotaExcess{Resource: "diskBytes", Requested: 31 << 30, Limit: 30 << 30}, domain.QuotaExcess{Resource: "vms", Requested: 1})
	setQuota(t, db, limits{"diskBytes": 30 << 30})
	if err := check(10); err != nil {
		t.Errorf("just fits: %v", err)
	}
}

func TestQuotaOfProject(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	setQuota(t, db, limits{"vms": 2})
	if p, err := db.UpdateProject(ctx, "web", ptr("New"), nil, nil); err != nil || p.Name != "New" || p.Quota["vms"] != 2 {
		t.Errorf("a new name: %+v %v", p, err)
	}
	setQuota(t, db, limits{})
	if _, err := db.GetProjectUsage(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no project: %v", err)
	}
	// The version before this one knows no quota.
	exec(t, db, `INSERT INTO projects (id, name, description) VALUES ('old', 'Old', '')`)
	if p, err := db.GetProjectSummary(ctx, "old"); err != nil || p.Quota == nil || len(p.Quota) != 0 {
		t.Errorf("%+v %v", p, err)
	}
}

func TestQuotaOfImages(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx, web := context.Background(), "web"
	used := func(want int64) {
		t.Helper()
		if u, err := db.GetProjectUsage(ctx, web); err != nil || u.Usage["imageBytes"] != want {
			t.Errorf("%v %v, want %d", u.Usage, err, want)
		}
	}
	// Each counts as its volume, to the byte where one more GiB begins.
	var total int64
	for i, size := range []int64{1, 1 << 20, 1014686023, 1014686024, 1014686025, 5 << 30, 123456789012} {
		if _, err := db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: fmt.Sprintf("s%d", i), OSType: "linux", FileName: "a", VirtualSizeBytes: size}); err != nil {
			t.Fatal(err)
		}
		total += domain.ImageCacheBytes(domain.MinRootDiskBytes(size))
		used(total)
	}
	exec(t, db, `UPDATE images SET status = 'Ready' WHERE project_id = 'web'`)

	// One that failed has no volume, so it takes nothing and leaves nothing to keep.
	broken, err := db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: "broken", OSType: "linux", FileName: "a", VirtualSizeBytes: 5 << 30})
	if err != nil {
		t.Fatal(err)
	}
	used(total + 6<<30)
	if ok, err := db.FailImageUpload(ctx, broken.ID, broken.CreatedAt, "cut off"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	used(total)
	if owned, err := db.ImageCacheVolumes(ctx); err != nil || owned[broken.CacheVolume] || len(owned) < 7 {
		t.Errorf("%v %v", owned, err)
	}

	// An image that was only a link gets a volume only when there is room.
	link, err := db.CreateImage(ctx, web, domain.CreateImageInput{Name: "link", OSType: "linux", SourceURL: "https://example.com/a.img"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetImageVirtualSize(ctx, link.ID, 5<<30); err != nil {
		t.Fatal(err)
	}
	cache := func() bool {
		t.Helper()
		saved, err := db.SetImageCacheState(ctx, link.ID, "", domain.ImageCacheState{CacheVolume: "image-" + link.ID, CacheStatus: domain.ImageCachePending, Status: "Ready"})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	setQuota(t, db, limits{"imageBytes": total + 6<<30 - 1})
	if cache() {
		t.Error("cached over the limit")
	}
	used(total)
	setQuota(t, db, limits{"imageBytes": total + 6<<30})
	if !cache() {
		t.Error("not cached with room")
	}
	used(total + 6<<30)
}

func TestPendingUploads(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx, web := context.Background(), "web"
	var wg sync.WaitGroup
	images, errs := make([]domain.Image, 25), make([]error, 25)
	for i := range errs {
		wg.Go(func() {
			images[i], errs[i] = db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: fmt.Sprintf("u%d", i), OSType: "linux", FileName: "a", VirtualSizeBytes: 1})
		})
	}
	wg.Wait()
	var made []domain.Image
	for i, err := range errs {
		if err == nil {
			made = append(made, images[i])
		} else if !errors.Is(err, ErrTooManyPendingUploads) {
			t.Error(err)
		}
	}
	if len(made) != maxPendingUploads {
		t.Fatalf("%d registered", len(made))
	}
	// Other images are not held up, and one that is sent makes room.
	if _, err := db.CreateImage(ctx, web, domain.CreateImageInput{Name: "link", OSType: "linux", SourceURL: "https://example.com/a.img"}); err != nil {
		t.Error(err)
	}
	if ok, err := db.FinishImageUpload(ctx, made[0].ID, made[0].CreatedAt); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: "next", OSType: "linux", FileName: "a", VirtualSizeBytes: 1}); err != nil {
		t.Error(err)
	}
}

func TestQuotaOfWorkersBesideLeavingOnes(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	k, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.9", 100, domain.KubernetesClusterInput{Name: "k", Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	addWorkers(t, db, k, 2)
	set := func(from, to int) error {
		_, err := db.SetKubernetesWorkerCount(ctx, "web", k.ID, k.Version, from, to)
		return err
	}
	setQuota(t, db, limits{"kubernetesWorkers": 3})
	if err := set(2, 0); err != nil {
		t.Fatal(err)
	}
	if err := set(0, 2); err != nil {
		t.Errorf("back before any left: %v", err)
	}
	if err := set(2, 0); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE kubernetes_workers SET deleting_at = now()`)
	wantExcess(t, "two beside two that leave", set(0, 2), domain.QuotaExcess{Resource: "kubernetesWorkers", Requested: 2, Used: 2, Limit: 3})
	setQuota(t, db, limits{"cpuMillis": 7999})
	wantExcess(t, "their vCPUs", set(0, 2), domain.QuotaExcess{Resource: "cpuMillis", Requested: 4000, Used: 4000, Limit: 7999})
	setQuota(t, db, limits{"kubernetesWorkers": 3})
	if err := set(0, 1); err != nil {
		t.Errorf("one beside two: %v", err)
	}
	// The two that leave and the one to come count for whatever else is made, before that one has a record.
	other := domain.KubernetesClusterInput{Name: "other", Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 1}
	_, err = db.CreateKubernetesCluster(ctx, "web", "10.0.0.10", 100, other)
	wantExcess(t, "another cluster", err, domain.QuotaExcess{Resource: "kubernetesWorkers", Requested: 1, Used: 3, Limit: 3})
	exec(t, db, `DELETE FROM kubernetes_workers`)
	if err := set(1, 2); err != nil {
		t.Errorf("after they left: %v", err)
	}
	if _, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.10", 100, other); err != nil {
		t.Errorf("another cluster after they left: %v", err)
	}
	// While one is replaced, both count. That is not held up.
	addWorkers(t, db, k, 2)
	exec(t, db, `UPDATE kubernetes_workers SET deleting_at = now() WHERE id = (SELECT min(id) FROM kubernetes_workers)`)
	if u, err := db.GetProjectUsage(ctx, "web"); err != nil || u.Usage["kubernetesWorkers"] != 4 {
		t.Errorf("replacing one: %v %v", u.Usage, err)
	}
}

// A broken worker is replaced in one change, also when the project has all it may have. As it counts until it has left,
// the change makes the project go over the limit.
func TestQuotaDoesNotHoldUpReplacingAWorker(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	k, err := db.CreateKubernetesCluster(ctx, "web", "10.0.0.9", 100, domain.KubernetesClusterInput{Name: "k", Version: "v1.36.0", SubnetID: subnetID, MachineTypeID: machineType, WorkerCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	k = addWorkers(t, db, k, 2)
	setQuota(t, db, limits{"kubernetesWorkers": 2, "cpuMillis": 4000})
	if k, err = db.ChangeKubernetesWorkers(ctx, k, 1, []string{k.Workers[0].ID}); err != nil || len(k.Workers) != 3 {
		t.Fatalf("replace one at the limit: %+v %v", k.Workers, err)
	}
	if u, err := db.GetProjectUsage(ctx, "web"); err != nil || u.Usage["kubernetesWorkers"] != 3 {
		t.Errorf("%v %v", u.Usage, err)
	}
}

// addWorkers records workers of a cluster as the sync loop does, and returns the cluster with them.
func addWorkers(t *testing.T, db *Postgres, k domain.KubernetesCluster, n int) domain.KubernetesCluster {
	t.Helper()
	read, err := db.GetKubernetesCluster(context.Background(), k.ProjectID, k.ID)
	if err == nil {
		read, err = db.ChangeKubernetesWorkers(context.Background(), read, n, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return read
}

func TestQuotaOfISOs(t *testing.T) {
	db, _, machineType := quotaDB(t)
	ctx := context.Background()
	iso := func(name string, size int64) string {
		t.Helper()
		image, err := db.CreatePublicImage(ctx, domain.CreateImageInput{Name: name, OSType: "linux", SourceURL: "https://example.com/a.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, db, `UPDATE images SET status = 'Ready', cache_status = 'Ready', cache_volume = 'image-' || id WHERE id = $1`, image.ID)
		return image.ID
	}
	const gib = int64(1) << 30
	in := domain.CreateVirtualMachineInput{Name: "a", MachineTypeID: machineType, Boot: &domain.BootFromISO{ISO: iso("windows", 5*gib), DriverISO: iso("drivers", gib/2), OSType: "windows"}}
	want := domain.QuotaExcess{Resource: "diskBytes", Requested: 27 * gib, Limit: 27*gib - 1}
	setQuota(t, db, limits{"diskBytes": 27*gib - 1})
	_, err := db.CreateVirtualMachine(ctx, "web", in)
	wantExcess(t, "vm", err, want)
	if _, err := db.CreateProject(ctx, "other", "Other", ""); err != nil {
		t.Fatal(err)
	}
	size := 9 * gib
	foreign, err := db.CreateImage(ctx, "other", domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	setQuota(t, db, limits{"diskBytes": 20 * gib})
	if err := db.CheckVirtualMachineQuota(ctx, "web", domain.CreateVirtualMachineInput{Name: "a", MachineTypeID: machineType, Boot: &domain.BootFromISO{ISO: foreign.ID, OSType: "linux"}}, nil); err != nil {
		t.Errorf("an image that the project cannot use: %v", err) // creating the VM says that
	}
	setQuota(t, db, limits{"diskBytes": 27*gib - 1})
	wantExcess(t, "check before", db.CheckVirtualMachineQuota(ctx, "web", in, nil), want)
	setQuota(t, db, limits{"diskBytes": 27 * gib})
	if err := db.CheckVirtualMachineQuota(ctx, "web", in, nil); err != nil {
		t.Error(err)
	}
	plan, err := db.CreateVirtualMachine(ctx, "web", in)
	if err != nil {
		t.Fatal(err)
	}
	for i, left := range []int64{21 * gib, 20 * gib} {
		if err := db.EjectCDROM(ctx, "web", plan.VirtualMachine.ID, i); err != nil {
			t.Fatal(err)
		}
		if u, err := db.GetProjectUsage(ctx, "web"); err != nil || u.Usage["diskBytes"] != left {
			t.Errorf("CD-ROM %d taken out: %v %v", i, u.Usage, err)
		}
	}
}
