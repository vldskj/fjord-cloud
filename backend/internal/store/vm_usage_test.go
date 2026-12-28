package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func usageVM(t *testing.T, db *Postgres, project, id string, made time.Time) {
	t.Helper()
	exec(t, db, `INSERT INTO virtual_machines (id, project_id, name, image_id, status, cpu, memory_bytes, root_disk_bytes, created_at)
VALUES ($1, $2, $1, 'platform-cirros', 'Running', 2, 100, 1000, $3)`, id, project, made)
}

func count(n int64) *int64 { return &n }

func saveUsage(t *testing.T, db *Postgres, at time.Time, samples ...domain.VMUsageSample) {
	t.Helper()
	if err := db.SaveVMUsage(context.Background(), at, samples); err != nil {
		t.Fatal(err)
	}
}

func usageOf(t *testing.T, db *Postgres, project, vm string, since time.Time) string {
	t.Helper()
	readings, err := db.ListVMUsage(context.Background(), project, vm, since)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	for _, r := range readings {
		switch {
		case r.Sample == nil:
			out += "off "
		case r.Sample.CPUNanos == nil:
			out += "unread "
		default:
			out += fmt.Sprintf("%d ", *r.Sample.CPUNanos)
		}
	}
	return out
}

func rowsIn(t *testing.T, db *Postgres, table string) (n int) {
	t.Helper()
	if err := db.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVMUsage(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	at := time.Now().Truncate(time.Microsecond).Add(-time.Hour)
	minute := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }
	usageVM(t, db, "platform", "platform-web", minute(-1))
	usageVM(t, db, "data", "data-web", minute(-1))
	whole := domain.VMUsageSample{VMID: "platform-web", StartedAt: at, VCPUs: 2, CountedAt: &at, CPUNanos: count(1), MemoryUsed: count(100), DiskRead: count(3), DiskWritten: count(4), NetReceived: count(5), NetSent: count(6)}
	saveUsage(t, db, minute(0), whole, domain.VMUsageSample{VMID: "data-web", StartedAt: at, VCPUs: 1, CPUNanos: count(70), MemoryUsed: count(101)},
		domain.VMUsageSample{VMID: "not-ours", StartedAt: at, VCPUs: 1, CPUNanos: count(1)})
	saveUsage(t, db, minute(1))
	saveUsage(t, db, minute(2), domain.VMUsageSample{VMID: "platform-web", StartedAt: minute(2), VCPUs: 2})

	if got := usageOf(t, db, "platform", "platform-web", minute(0)); got != "1 off unread " {
		t.Errorf("got %q", got)
	}
	if got := usageOf(t, db, "platform", "platform-web", minute(1)); got != "off unread " {
		t.Errorf("since the second: %q", got)
	}
	if got := usageOf(t, db, "platform", "data-web", minute(0)); got != "" {
		t.Errorf("another project's: %q", got)
	}
	if got := rowsIn(t, db, "vm_usage"); got != 3 {
		t.Errorf("%d rows; what is not a VM of ours must not be kept", got)
	}
	readings, err := db.ListVMUsage(ctx, "platform", "platform-web", minute(0))
	if err != nil {
		t.Fatal(err)
	}
	s := readings[0].Sample
	if !readings[0].At.Equal(at) || !s.StartedAt.Equal(at) || s.VCPUs != 2 || !s.CountedAt.Equal(at) || *s.MemoryUsed != 100 || *s.DiskRead != 3 || *s.DiskWritten != 4 || *s.NetReceived != 5 || *s.NetSent != 6 {
		t.Errorf("%+v %+v", readings[0], s)
	}
	if others, err := db.ListVMUsage(ctx, "data", "data-web", minute(0)); err != nil || others[0].Sample.MemoryUsed != nil || others[0].Sample.CPUNanos == nil || others[0].Sample.CountedAt != nil {
		t.Errorf("more memory than the VM has: %+v %v", others[0].Sample, err)
	}

	if err := db.DeleteOldVMUsage(ctx, minute(1)); err != nil {
		t.Fatal(err)
	}
	if got := usageOf(t, db, "platform", "platform-web", minute(0)); got != "off unread " || rowsIn(t, db, "vm_usage") != 1 {
		t.Errorf("after deleting the first: %q", got)
	}
}

// An ID is made from the name, so a new VM can have that of one that was deleted.
func TestVMUsageOfAnEarlierVM(t *testing.T) {
	db := accountDB(t)
	at := time.Now().Truncate(time.Microsecond).Add(-time.Hour)
	usageVM(t, db, "platform", "platform-web", at.Add(-time.Hour))
	old := domain.VMUsageSample{VMID: "platform-web", StartedAt: at.Add(-time.Hour), VCPUs: 1, CPUNanos: count(9)}
	saveUsage(t, db, at, old)
	exec(t, db, `DELETE FROM virtual_machines WHERE id = 'platform-web'`)
	usageVM(t, db, "platform", "platform-web", at.Add(30*time.Second))
	if got := usageOf(t, db, "platform", "platform-web", at.Add(-time.Hour)); got != "" {
		t.Errorf("the earlier VM's: %q", got)
	}
	// The cluster may still have the earlier one for a moment.
	saveUsage(t, db, at.Add(time.Minute), old)
	if got := usageOf(t, db, "platform", "platform-web", at.Add(-time.Hour)); got != "off " {
		t.Errorf("the earlier VM that still runs: %q", got)
	}
}

// Deleting a VM keeps its row locked while the cluster works. That must not hold up the round.
func TestVMUsageWhileAVMIsDeleted(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	at := time.Now().Truncate(time.Microsecond)
	usageVM(t, db, "platform", "platform-web", at.Add(-time.Hour))
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM virtual_machines WHERE id = 'platform-web'`); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := db.SaveVMUsage(short, at, []domain.VMUsageSample{{VMID: "platform-web", StartedAt: at, VCPUs: 1}}); err != nil {
		t.Errorf("the round waited: %v", err)
	}
	if err := db.DeleteOldVMUsage(short, at.Add(time.Minute)); err != nil {
		t.Errorf("deleting waited: %v", err)
	}
}

// Whoever holds the tables up, the round ends in its time and gives its connection back.
func TestVMUsageGivesUp(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE vm_usage_rounds`); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	if err := db.SaveVMUsage(short, time.Now(), nil); err == nil || time.Since(began) > 5*time.Second {
		t.Errorf("after %s: %v", time.Since(began), err)
	}
	for until := time.Now().Add(5 * time.Second); db.pool.Stat().AcquiredConns() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%d connections are in use", db.pool.Stat().AcquiredConns())
		}
	}
}
