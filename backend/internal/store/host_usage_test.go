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
	if s, err := db.LastStorageUsage(ctx); err != nil || len(s) != 0 {
		t.Errorf("at first: %+v %v", s, err)
	}
	whole := domain.HostUsageSample{Host: "a", Answered: true, Cores: 4, CountedAt: &at, CPUNanos: count(1), MemoryUsed: count(2), MemoryTotal: count(3), DiskUsed: count(4), DiskTotal: count(5)}
	for i, storage := range [][]domain.StorageUsage{{{Storage: "nfs", UsedBytes: 1, TotalBytes: 10}, {Storage: "ssd", UsedBytes: 5, TotalBytes: 6}}, {{Storage: "nfs", UsedBytes: 2, TotalBytes: 10}}, nil} {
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
	if s, err := db.LastStorageUsage(ctx); err != nil || len(s) != 2 || s["nfs"].UsedBytes != 2 || s["nfs"].TotalBytes != 10 || !s["nfs"].At.Equal(at.Add(time.Minute)) || s["ssd"].UsedBytes != 5 || !s["ssd"].At.Equal(at) {
		t.Errorf("%+v %v", s, err)
	}
	if err := db.DeleteOldHostUsage(ctx, at.Add(2*time.Minute)); err != nil || rowsIn(t, db, "host_usage") != 2 || rowsIn(t, db, "storage_readings") != 3 {
		t.Errorf("after deleting: %v", err)
	}
}

// The tables stay when a trial of a version is over, also those of one from before the counts had a time.
func TestUsageTablesOfAnEarlierVersion(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	exec(t, db, `ALTER TABLE vm_usage DROP COLUMN counted_at`)
	exec(t, db, `ALTER TABLE host_usage DROP COLUMN counted_at`)
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if err := db.SaveHostUsage(ctx, at, []domain.HostUsageSample{{Host: "a", CountedAt: &at}}, nil); err != nil {
		t.Error(err)
	}
	usageVM(t, db, "platform", "platform-web", at)
	saveUsage(t, db, at, domain.VMUsageSample{VMID: "platform-web", StartedAt: at, VCPUs: 1, CountedAt: &at})
	if got := usageOf(t, db, "platform", "platform-web", at.Add(-time.Second)); got != "unread " {
		t.Errorf("got %q", got)
	}
}

// What the version before the counts had a time writes, when it is put back. Its counts are of no use without one.
func TestUsageOfAnEarlierVersion(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	at := time.Now().Truncate(time.Microsecond)
	usageVM(t, db, "platform", "platform-web", at)
	exec(t, db, `INSERT INTO vm_usage_rounds (at) VALUES ($1)`, at)
	exec(t, db, `INSERT INTO vm_usage (vm_id, at, started_at, vcpus, cpu_ns, memory_used, disk_read, disk_written, net_received, net_sent)
VALUES ('platform-web', $1, $1, 2, 1, 2, 3, 4, 5, 6)`, at)
	exec(t, db, `INSERT INTO host_usage (host, at, answered, cores, cpu_ns, memory_used, memory_total, disk_used, disk_total)
VALUES ('a', $1, true, 4, 1, 2, 3, 4, 5)`, at)
	if vms, err := db.ListVMUsage(ctx, "platform", "platform-web", at); err != nil || len(vms) != 1 || vms[0].Sample == nil || vms[0].Sample.CountedAt != nil || *vms[0].Sample.CPUNanos != 1 {
		t.Errorf("%+v %v", vms, err)
	}
	if hosts, err := db.ListHostUsage(ctx, "a", at); err != nil || len(hosts) != 1 || hosts[0].CountedAt != nil || *hosts[0].CPUNanos != 1 {
		t.Errorf("%+v %v", hosts, err)
	}
}
