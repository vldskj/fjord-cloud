package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestAudit(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	clean := func() { _, _ = db.pool.Exec(ctx, `DELETE FROM audit_logs`) }
	clean()
	t.Cleanup(clean)
	read := func() []domain.AuditEntry {
		t.Helper()
		entries, err := db.ListAudit(ctx, domain.AuditFilter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	// Neither the user nor the project has to exist: the log outlives them.
	id, err := db.StartAudit(ctx, domain.AuditEntry{UserID: "minji", ProjectID: "no-more", Action: "POST /vms"})
	if err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 1 || e[0].ID != id || e[0].Status != 0 || e[0].Count != 1 || time.Since(e[0].At) > time.Minute {
		t.Fatalf("started: %+v", e)
	}
	if err := db.FinishAudit(ctx, id, domain.AuditEntry{TargetID: "web", TargetName: "Web", Status: 409, ErrorCode: "BUSY", Detail: "role:admin"}); err != nil {
		t.Fatal(err)
	}
	if e := read()[0]; e.UserID != "minji" || e.ProjectID != "no-more" || e.Action != "POST /vms" || e.TargetID != "web" || e.TargetName != "Web" || e.Status != 409 || e.ErrorCode != "BUSY" || e.Detail != "role:admin" || e.Result != "failed" {
		t.Errorf("finished: %+v", e)
	}
	clean()

	// The project's name is the one it had then.
	if _, err := db.pool.Exec(ctx, `INSERT INTO projects (id, name, description) VALUES ('audited', 'Before', '')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM projects WHERE id = 'audited'`) })
	refused := domain.AuditEntry{UserID: "minji", ProjectID: "audited", Action: "GET /vms", Status: 404}
	if _, err := db.StartAudit(ctx, refused); err != nil {
		t.Fatal(err)
	}
	if err := db.CountAudit(ctx, refused); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `DELETE FROM projects WHERE id = 'audited'`); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 2 || e[0].ProjectName != "Before" || e[1].ProjectName != "Before" {
		t.Errorf("project name: %+v", e)
	}
	clean()

	nobody := domain.AuditEntry{Action: "POST /login", Status: 401, ErrorCode: "LOGIN_FAILED"}
	minji := nobody
	minji.UserID = "minji"
	for _, e := range []domain.AuditEntry{nobody, nobody, minji, nobody} {
		if err := db.CountAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if e := read(); len(e) != 2 || e[0].UserID != "minji" || e[0].Count != 1 || e[1].UserID != "" || e[1].Count != 3 {
		t.Fatalf("counted: %+v", e)
	}
	// After a minute there is a new line, and old ones go.
	if _, err := db.pool.Exec(ctx, `UPDATE audit_logs SET at = now() - interval '2 minutes'`); err != nil {
		t.Fatal(err)
	}
	if err := db.CountAudit(ctx, nobody); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 3 || e[0].Count != 1 {
		t.Errorf("a minute later: %+v", e)
	}
	if err := db.DeleteOldAudit(ctx, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 1 {
		t.Errorf("after deleting old ones: %+v", e)
	}
}

func TestAuditName(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	if _, err := db.pool.Exec(ctx, `
INSERT INTO networks (id, project_id, name, cidr, ovn_vpc_name, status) VALUES ('n', 'platform', 'net', '10.0.0.0/16', 'v', 'Ready');
INSERT INTO floating_ips (id, project_id, address) VALUES ('f', 'platform', '10.9.0.1');
INSERT INTO machine_types (id, name, cpu, memory_bytes, root_disk_bytes) VALUES ('m', 'Named', 1, 1, 1);`); err != nil {
		t.Fatal(err)
	}
	for param := range AuditNames { // every one can be asked
		if name, err := db.AuditName(ctx, "platform", param, "none"); name != "" || err != nil {
			t.Errorf("%s: %q %v", param, name, err)
		}
	}
	for _, c := range []struct{ project, param, id, want string }{
		{"platform", "networkID", "n", "net"},
		{"data", "networkID", "n", ""}, // of another project
		{"platform", "floatingIPID", "f", "10.9.0.1"},
		{"data", "floatingIPID", "f", ""},
		{"", "machineTypeID", "m", "Named"},
		{"platform", "vmID", "n", ""},
		{"platform", "index", "0", ""},
	} {
		if name, err := db.AuditName(ctx, c.project, c.param, c.id); name != c.want || err != nil {
			t.Errorf("%+v: %q %v", c, name, err)
		}
	}
}

func TestAuditFilter(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	clean := func() { _, _ = db.pool.Exec(ctx, `DELETE FROM audit_logs`) }
	clean()
	t.Cleanup(clean)
	for _, e := range []domain.AuditEntry{
		{UserID: "minji", ProjectID: "data", TargetID: "data-old", Status: 204},
		{UserID: "minji", ProjectID: "data", TargetID: "data-web", Status: 101},
		{UserID: "jun", ProjectID: "data", TargetID: "data-WEB_2", Status: 404, ErrorCode: "PROJECT_NOT_FOUND"},
		{UserID: "jun", ProjectID: "platform", TargetID: "vm%", Status: 404, ErrorCode: "VM_NOT_FOUND"},
		{UserID: "", Status: 429, ErrorCode: "LOGIN_LOCKED"},
		{UserID: "root", Status: 502},
		{UserID: "root", TargetID: "left", Status: 499, ErrorCode: "VM_NOT_FOUND"},
		{UserID: "root", TargetID: "running"},
	} {
		e.Action = "x"
		if err := db.CountAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.pool.Exec(ctx, `UPDATE audit_logs SET target_name = 'Shop' WHERE target_id = 'data-web'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE audit_logs SET at = now() - interval '2 days' WHERE target_id = 'data-old'`); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		filter domain.AuditFilter
		want   string // the users and targets, newest first
	}{
		"all":               {domain.AuditFilter{}, "root/running root/left root/ / jun/vm% jun/data-WEB_2 minji/data-web minji/data-old"},
		"limit":             {domain.AuditFilter{Limit: 2}, "root/running root/left"},
		"project":           {domain.AuditFilter{ProjectID: "platform"}, "jun/vm%"},
		"since":             {domain.AuditFilter{Since: time.Now().Add(-time.Hour), ProjectID: "data"}, "jun/data-WEB_2 minji/data-web"},
		"ok":                {domain.AuditFilter{Result: "ok"}, "minji/data-web minji/data-old"},
		"refused":           {domain.AuditFilter{Result: "refused"}, "/ jun/data-WEB_2"},
		"cancelled":         {domain.AuditFilter{Result: "cancelled"}, "root/left"},
		"failed":            {domain.AuditFilter{Result: "failed"}, "root/ jun/vm%"},
		"user":              {domain.AuditFilter{Search: "MINJ"}, "minji/data-web minji/data-old"},
		"target":            {domain.AuditFilter{Search: "web"}, "jun/data-WEB_2 minji/data-web"},
		"name":              {domain.AuditFilter{Search: "shop"}, "minji/data-web"},
		"no pattern":        {domain.AuditFilter{Search: "%"}, "jun/vm%"},
		"no pattern either": {domain.AuditFilter{Search: "b_2"}, "jun/data-WEB_2"},
	} {
		if c.filter.Limit == 0 {
			c.filter.Limit = 10
		}
		entries, err := db.ListAudit(ctx, c.filter)
		var got []string
		for _, e := range entries {
			got = append(got, e.UserID+"/"+e.TargetID)
		}
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%s: %v %q, want %q", name, err, got, c.want)
		}
	}

	first, err := db.ListAudit(ctx, domain.AuditFilter{Limit: 4})
	if err != nil || len(first) != 4 || first[0].Result != "unknown" {
		t.Fatalf("%v %+v", err, first)
	}
	rest, err := db.ListAudit(ctx, domain.AuditFilter{Limit: 10, Before: first[3].ID})
	if err != nil || len(rest) != 4 || rest[0].TargetID != "vm%" {
		t.Errorf("the page after: %v %+v", err, rest)
	}
}
