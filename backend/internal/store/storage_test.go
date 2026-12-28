package store

import (
	"context"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestStorageAnswers(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	at := time.Now().Truncate(time.Microsecond).Add(-time.Hour)
	minute := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }
	silences := func(when string, want map[string][3]int) {
		t.Helper()
		got, err := db.StorageSilences(ctx)
		if err != nil || len(got) != len(want) {
			t.Errorf("%s: %+v %v", when, got, err)
		}
		for name, w := range want {
			if s := got[name]; s.Times != w[0] || !s.First.Equal(minute(w[1])) || !s.Last.Equal(minute(w[2])) {
				t.Errorf("%s: %s %+v", when, name, s)
			}
		}
	}
	silences("never asked", nil)
	// ssd answers once and never again; far never does.
	for n, answered := range []bool{false, false, true, false, false, false, true} {
		if err := db.SaveStorageAnswers(ctx, minute(n), map[string]bool{"nfs": answered, "ssd": n == 0, "far": false}); err != nil {
			t.Fatal(err)
		}
		switch n {
		case 1:
			silences("nfs never answered", map[string][3]int{"ssd": {1, 1, 1}})
		case 5:
			silences("both gone", map[string][3]int{"nfs": {3, 3, 5}, "ssd": {5, 1, 5}})
		case 6:
			silences("nfs back", map[string][3]int{"ssd": {6, 1, 6}})
		}
	}
	if a, err := db.ListStorageAnswers(ctx, "nfs", minute(5)); err != nil || len(a) != 2 || a[0].Answered || !a[1].Answered || !a[1].At.Equal(minute(6)) {
		t.Errorf("%+v %v", a, err)
	}
	for n := range 3 {
		if err := db.SaveHostUsage(ctx, minute(n), nil, []domain.StorageUsage{{Storage: "nfs", UsedBytes: int64(n), TotalBytes: 10}, {Storage: "ssd", UsedBytes: 9, TotalBytes: 9}}); err != nil {
			t.Fatal(err)
		}
	}
	if u, err := db.ListStorageUsage(ctx, "nfs", minute(1)); err != nil || len(u) != 2 || u[0].UsedBytes != 1 || u[1].TotalBytes != 10 || !u[0].At.Equal(minute(1)) {
		t.Errorf("%+v %v", u, err)
	}
	// ssd answered at 0 only, which is kept however old it is: it is still gone, not one that never answered.
	defer func() {
		if err := db.DeleteOldStorageUsage(ctx, minute(5)); err != nil {
			t.Fatal(err)
		}
		silences("long gone", map[string][3]int{"ssd": {2, 5, 6}})
		// The API was off for ten hours: what it missed before does not go on with what it misses now.
		for _, n := range []int{606, 607} {
			if err := db.SaveStorageAnswers(ctx, minute(n), map[string]bool{"ssd": false}); err != nil {
				t.Fatal(err)
			}
			silences("after a pause", map[string][3]int{"ssd": {n - 605, 606, n}})
		}
	}()
	// The version before wrote without a name. It can again when it comes back, and what it left goes with the rest.
	old := `INSERT INTO storage_usage (at, used, total) VALUES ($1, 1, 2)`
	exec(t, db, old, minute(0))
	exec(t, db, hostUsageSchema)
	exec(t, db, old, minute(2))
	if err := db.DeleteOldStorageUsage(ctx, minute(2)); err != nil || rowsIn(t, db, "storage_usage") != 1 || rowsIn(t, db, "storage_readings") != 2 || rowsIn(t, db, "storage_answers") != 16 {
		t.Errorf("after deleting: %v", err)
	}
}

// What the page of the storage says of a project is what its quota counts.
func TestStorageAllocation(t *testing.T) {
	db, _, machineType := quotaDB(t)
	ctx := context.Background()
	const gib = int64(1) << 30
	size := 5 * gib
	public, err := db.CreatePublicImage(ctx, domain.CreateImageInput{Name: "windows", OSType: "windows", SourceURL: "https://example.com/a.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE images SET status = 'Ready', cache_status = 'Ready', cache_volume = 'image-' || id WHERE id = $1`, public.ID)
	var before int64
	if _, before, err = db.StorageAllocation(ctx); err != nil {
		t.Fatal(err)
	}
	vm, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: "a", MachineTypeID: machineType, Boot: &domain.BootFromISO{ISO: public.ID, OSType: "windows"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertMedia(ctx, "web", vm.VirtualMachine.ID, public.ID); err != nil {
		t.Fatal(err)
	}
	web := "web"
	if _, err := db.CreateUploadImage(ctx, &web, domain.CreateUploadImageInput{Name: "own", OSType: "linux", FileName: "a", VirtualSizeBytes: 2 * gib}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO volumes (id, project_id, name, size_bytes) VALUES ('web-v', 'web', 'v', $1)`, 7*gib)
	exec(t, db, `INSERT INTO snapshots (id, project_id, name, volume_id, volume_name, size_bytes) VALUES ('web-s', 'web', 's', 'web-v', 'v', $1)`, 3*gib)
	exec(t, db, `UPDATE images SET cache_status = 'Failed', cache_volume = 'image-x' WHERE id = 'platform-cirros'`)

	projects, images, err := db.StorageAllocation(ctx)
	if err != nil || len(projects) < 2 {
		t.Fatalf("%+v %v", projects, err)
	}
	if images != 6*gib || before < images { // a volume a little bigger than what is in it
		t.Errorf("public images: %d, before %d", images, before)
	}
	total := func(p domain.ProjectStorage) int64 {
		return p.RootDiskBytes + p.VolumeBytes + p.ImageBytes + p.SnapshotBytes
	}
	for i, p := range projects {
		if i > 0 && total(p) > total(projects[i-1]) {
			t.Errorf("%s comes after one with less", p.ProjectID)
		}
		u, err := db.GetProjectUsage(ctx, p.ProjectID)
		if err != nil || u.Usage["diskBytes"] != p.RootDiskBytes+p.VolumeBytes || u.Usage["imageBytes"] != p.ImageBytes || u.Usage["snapshotBytes"] != p.SnapshotBytes {
			t.Errorf("%+v, but the quota counts %v %v", p, u.Usage, err)
		}
	}
	if p := projects[0]; p.ProjectID != "web" || p.ProjectName == "" || p.RootDiskBytes != (20+6+6)*gib || // the root disk, the ISO it is installed from, and the one put in
		p.VolumeBytes != 7*gib || p.ImageBytes != 3*gib || p.SnapshotBytes != 3*gib {
		t.Errorf("%+v", p)
	}
}
