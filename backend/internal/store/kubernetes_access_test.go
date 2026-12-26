package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestKubernetesAccess(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, _ := sgTestVPC(t, db, "k8s-access", 72)
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "p", "10.72.2.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DeleteSubnet(ctx, "platform", subnet.ID, nil) })
	m, err := db.CreateMachineType(ctx, domain.MachineTypeInput{Name: "access-" + network.ID, CPU: 2, MemoryBytes: 4 << 30, RootDiskBytes: 20 << 30})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteMachineType(ctx, m.ID) })
	k, err := db.CreateKubernetesCluster(ctx, "platform", "10.72.2.250", 1000, domain.KubernetesClusterInput{Name: "access", Version: "v1.36.0", SubnetID: subnet.ID, MachineTypeID: m.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteKubernetesCluster(ctx, k.ID) })
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	users := []string{"access-member", "access-admin", "access-left", "access-off", "access-gone"}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, users) })
	for _, id := range users {
		run(`INSERT INTO users (id, display_name, password_hash, role) VALUES ($1, 'Name', 'x', CASE WHEN $1 = 'access-admin' THEN 'admin' ELSE 'user' END)`, id)
		if id != "access-admin" && id != "access-left" {
			run(`INSERT INTO project_members (project_id, user_id) VALUES ('platform', $1)`, id)
		}
		for range 2 {
			if err := db.StartKubernetesAccess(ctx, k.ID, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(`UPDATE users SET disabled = true WHERE id = 'access-off'`)
	run(`UPDATE users SET disabled = true, deleted_at = now() WHERE id = 'access-gone'`)
	until := time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC)
	if err := db.SetKubernetesAccess(ctx, k.ID, "access-member", "", "uid", until); err != nil {
		t.Fatal(err)
	}
	if err := db.SetKubernetesAccess(ctx, k.ID, "access-member", "other", "late", until); !errors.Is(err, ErrNotFound) {
		t.Errorf("an account that is not the one of the row was replaced: %v", err)
	}
	read := func() map[string]domain.KubernetesAccess {
		t.Helper()
		rows, err := db.ListKubernetesAccess(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]domain.KubernetesAccess{}
		for _, row := range rows {
			found[row.UserID] = row
		}
		return found
	}
	rows := read()
	for id, allowed := range map[string]bool{"access-member": true, "access-admin": true, "access-left": false, "access-off": false, "access-gone": false} {
		if row, ok := rows[id]; !ok || row.Allowed != allowed || row.DisplayName != "Name" {
			t.Errorf("%s: %+v", id, row)
		}
	}
	if row := rows["access-member"]; row.AccountUID != "uid" || !row.ExpiresAt.Equal(until) || !rows["access-admin"].ExpiresAt.IsZero() {
		t.Errorf("%+v", rows)
	}
	if err := db.ResetKubernetesAccess(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if row := read()["access-member"]; row.AccountUID != "" || row.ExpiresAt.IsZero() {
		t.Errorf("after a reset %+v", row)
	}
	if err := db.DeleteKubernetesAccess(ctx, k.ID, "access-member"); err != nil {
		t.Fatal(err)
	}
	if len(read()) != 4 {
		t.Error("the row stays")
	}
}
