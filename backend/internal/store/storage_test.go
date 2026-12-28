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
	silence := func(name string, times, first, last int) {
		t.Helper()
		s, err := db.StorageSilence(ctx)
		if err != nil || s.Times != times || (times > 0 && (!s.First.Equal(minute(first)) || !s.Last.Equal(minute(last)))) {
			t.Errorf("%s: %+v %v", name, s, err)
		}
	}
	silence("never asked", 0, 0, 0)
	for n, answered := range []bool{false, false, true, false, false, false, true} {
		if err := db.SaveStorageAnswer(ctx, minute(n), answered); err != nil {
			t.Fatal(err)
		}
		switch n {
		case 1:
			silence("never answered", 0, 0, 0)
		case 5:
			silence("gone", 3, 3, 5)
		case 6:
			silence("back", 0, 0, 0)
		}
	}
	if a, err := db.ListStorageAnswers(ctx, minute(5)); err != nil || len(a) != 2 || a[0].Answered || !a[1].Answered || !a[1].At.Equal(minute(6)) {
		t.Errorf("%+v %v", a, err)
	}
	for n := range 3 {
		if err := db.SaveHostUsage(ctx, minute(n), nil, &domain.StorageUsage{UsedBytes: int64(n), TotalBytes: 10}); err != nil {
			t.Fatal(err)
		}
	}
	if u, err := db.ListStorageUsage(ctx, minute(1)); err != nil || len(u) != 2 || u[0].UsedBytes != 1 || u[1].TotalBytes != 10 || !u[0].At.Equal(minute(1)) {
		t.Errorf("%+v %v", u, err)
	}
	if err := db.DeleteOldStorageUsage(ctx, minute(2)); err != nil || rowsIn(t, db, "storage_usage") != 1 || rowsIn(t, db, "storage_answers") != 5 {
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
	if _, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: "a", MachineTypeID: machineType, Boot: &domain.BootFromISO{ISO: public.ID, OSType: "windows"}}); err != nil {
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
	if p := projects[0]; p.ProjectID != "web" || p.ProjectName == "" || p.RootDiskBytes <= 6*gib || p.VolumeBytes != 7*gib || p.ImageBytes != 3*gib || p.SnapshotBytes != 3*gib {
		t.Errorf("%+v", p)
	}
}
