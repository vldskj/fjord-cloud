package store

import (
	"context"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestHostUsage(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	at := time.Now().Truncate(time.Microsecond).Add(-time.Hour)
	if s, err := db.LastStorageUsage(ctx); err != nil || s != nil {
		t.Errorf("at first: %+v %v", s, err)
	}
	whole := domain.HostUsageSample{Host: "a", Answered: true, Cores: 4, CountedAt: &at, CPUNanos: count(1), MemoryUsed: count(2), MemoryTotal: count(3), DiskUsed: count(4), DiskTotal: count(5)}
	for i, storage := range []*domain.StorageUsage{{UsedBytes: 1, TotalBytes: 10}, {UsedBytes: 2, TotalBytes: 10}, nil} {
		if err := db.SaveHostUsage(ctx, at.Add(time.Duration(i)*time.Minute), []domain.HostUsageSample{whole, {Host: "b", Cores: 8}}, storage); err != nil {
			t.Fatal(err)
		}
	}
	all, err := db.ListHostUsage(ctx, "", at)
	if err != nil || len(all) != 6 || all[0].Host != "a" || all[5].Host != "b" || !all[1].At.After(all[0].At) {
		t.Fatalf("%+v %v", all, err)
	}
	if a := all[0]; !a.At.Equal(at) || !a.Answered || a.Cores != 4 || !a.CountedAt.Equal(at) || *a.CPUNanos != 1 || *a.MemoryUsed != 2 || *a.MemoryTotal != 3 || *a.DiskUsed != 4 || *a.DiskTotal != 5 {
		t.Errorf("%+v", a)
	}
	if b := all[5]; b.Answered || b.CountedAt != nil || b.CPUNanos != nil || b.DiskTotal != nil {
		t.Errorf("%+v", b)
	}
	if one, err := db.ListHostUsage(ctx, "b", at.Add(time.Minute)); err != nil || len(one) != 2 || one[0].Host != "b" {
		t.Errorf("%+v %v", one, err)
	}
	if s, err := db.LastStorageUsage(ctx); err != nil || s == nil || s.UsedBytes != 2 || s.TotalBytes != 10 || !s.At.Equal(at.Add(time.Minute)) {
		t.Errorf("%+v %v", s, err)
	}
	if err := db.DeleteOldHostUsage(ctx, at.Add(2*time.Minute)); err != nil || rowsIn(t, db, "host_usage") != 2 || rowsIn(t, db, "storage_usage") != 0 {
		t.Errorf("after deleting: %v", err)
	}
}
