package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"
)

// scripts/lib/carry-over.sh between the database from before a restore and one made of a backup.
func TestCarryOverAfterARestore(t *testing.T) {
	admin, adminURL := openStoreTestDB(t)
	if _, err := osexec.LookPath("psql"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("psql is required")
	}
	ctx := context.Background()
	at, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UnixNano()
	open := func(role, setUp string) (*Postgres, string) {
		name := fmt.Sprintf("carry_over_test_%s_%d", role, stamp)
		if _, err := admin.pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		at := *at
		at.Path = "/" + name
		db, err := NewPostgres(at.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			db.Close()
			if _, err := admin.pool.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		})
		if err := db.ApplySchema(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.pool.Exec(ctx, setUp); err != nil {
			t.Fatal(err)
		}
		return db, name
	}
	password, _ := at.User.Password()
	run := func(args ...string) (string, error) {
		cmd := osexec.Command("bash", append([]string{"../../../scripts/lib/carry-over.sh"}, args...)...)
		cmd.Env = append(os.Environ(), "PGHOST="+at.Hostname(), "PGPORT="+at.Port(), "PGUSER="+at.User.Username(), "PGPASSWORD="+password)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	read := func(db *Postgres, query string) string {
		t.Helper()
		var text string
		if err := db.pool.QueryRow(ctx, `SELECT coalesce(string_agg(r::text, ' ' ORDER BY r::text), '') FROM (`+query+`) r`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}

	const users = `INSERT INTO users (id, display_name, password_hash, role, disabled, must_change_password, created_at)
		SELECT id, id, 'hash-old', role, false, false, '2026-01-01Z' FROM (VALUES ('boss','admin'), ('same','user'), ('gone','user'), ('off','user'), ('pass','user'), ('demoted','admin'), ('moved','user'), ('raised','user'), ('again','user')) v (id, role);
		INSERT INTO project_members (project_id, user_id) VALUES ('platform','moved'), ('platform','same');
		INSERT INTO audit_logs (at, user_id, action, status) VALUES ('2026-01-02Z','boss','a1',200), ('2026-01-03Z','boss','a2',0), ('2026-01-03Z','','login',401), ('2026-01-03Z','','login',401);`
	restored, restoredName := open("restored", users)
	before, beforeName := open("before", users+`
		UPDATE users SET disabled = true, deleted_at = now(), password_hash = '' WHERE id = 'gone';
		UPDATE users SET disabled = true WHERE id = 'off';
		UPDATE users SET password_hash = 'hash-new' WHERE id = 'pass';
		UPDATE users SET role = 'user' WHERE id = 'demoted';
		UPDATE users SET role = 'admin' WHERE id = 'raised';
		UPDATE users SET created_at = '2026-02-01Z', password_hash = 'hash-other' WHERE id = 'again';
		DELETE FROM project_members WHERE user_id = 'moved'; INSERT INTO project_members (project_id, user_id) VALUES ('data','moved');
		INSERT INTO users (id, display_name, password_hash, role) VALUES ('late','late','hash-late','admin');
		UPDATE audit_logs SET status = 409, target_id = 't', target_name = 'T', error_code = 'E', detail = 'd' WHERE action = 'a2';
		UPDATE audit_logs SET count = 57 WHERE id = (SELECT max(id) FROM audit_logs);
		INSERT INTO audit_logs (at, user_id, action, status) VALUES ('2026-01-03Z','','login',401);
		INSERT INTO audit_logs (at, user_id, action, status, target_name, detail) VALUES ('2026-01-04Z','late','a3',200,'New',E'two\nlines\t\\.');`)
	was := read(before, `SELECT * FROM users`)

	want := `again: is another account than before, with the same ID (gets disabled)
demoted: was not an admin
gone: was deleted
moved: was not a member of platform
moved: was a member of data (is not added)
off: was disabled
pass: had another password
raised: was an admin (stays a user)
late: is not in the backup (is gone)
`
	if got := must("show", beforeName, restoredName); got != want {
		t.Errorf("shows\n%s\nwant\n%s", got, want)
	}
	if got := read(restored, `SELECT 1 FROM users WHERE disabled OR password_hash <> 'hash-old'`); got != "" {
		t.Error("show changes something")
	}
	for range 2 { // a finish that is gone on with does it again
		must("accounts", beforeName, restoredName)
		must("audit", beforeName, restoredName, "daily-1.sql.gz")
	}
	if got, want := read(restored, `SELECT id, password_hash, role, disabled FROM users`),
		"(again,hash-old,user,t) (boss,hash-old,admin,f) (demoted,hash-old,user,f) (gone,hash-old,user,t) (moved,hash-old,user,f) (off,hash-old,user,t) (pass,hash-new,user,f) (raised,hash-old,user,f) (same,hash-old,user,f)"; got != want {
		t.Errorf("users\n%s\nwant\n%s", got, want)
	}
	if got := read(restored, `SELECT user_id, project_id FROM project_members`); got != "(same,platform)" {
		t.Errorf("members %s", got)
	}
	var log string
	if err := restored.pool.QueryRow(ctx, `SELECT string_agg(action || '|' || target_id || target_name || '|' || detail || '|' || status || error_code || '|' || count, ',' ORDER BY id) FROM audit_logs`).Scan(&log); err != nil {
		t.Fatal(err)
	}
	if want := "a1|||200|1,a2|tT|d|409E|1,login|||401|1,login|||401|57,login|||401|1,a3|New|two\nlines\t\\.|200|1,database restore|" + beforeName + "|daily-1.sql.gz|200|1"; log != want {
		t.Errorf("audit log %q, want %q", log, want)
	}
	if read(before, `SELECT * FROM users`) != was {
		t.Error("the database from before changed")
	}

	// Another restore after this one: the same entries have other numbers.
	if _, err := restored.pool.Exec(ctx, `DELETE FROM audit_logs WHERE action = 'database restore';
		ALTER TABLE audit_logs ALTER id SET GENERATED BY DEFAULT; UPDATE audit_logs SET id = id + 1000; ALTER TABLE audit_logs ALTER id SET GENERATED ALWAYS`); err != nil {
		t.Fatal(err)
	}
	must("audit", beforeName, restoredName, "daily-1.sql.gz")
	if got := read(restored, `SELECT count(*) FROM audit_logs`); got != "(7)" {
		t.Errorf("%s entries after another restore", got)
	}

	// Nobody could manage it any more: nothing is changed.
	if _, err := before.pool.Exec(ctx, `UPDATE users SET disabled = true WHERE id = 'boss'`); err != nil {
		t.Fatal(err)
	}
	if got := must("show", beforeName, restoredName); !strings.Contains(got, "\n!no admin") {
		t.Errorf("does not say that no admin is left:\n%s", got)
	}
	if out, err := run("accounts", beforeName, restoredName); err == nil || read(restored, `SELECT id FROM users WHERE id = 'boss' AND NOT disabled`) == "" {
		t.Errorf("leaves no admin: %s", out)
	}
	// A log that cannot be read leaves the restored one alone, and says nothing of passwords.
	if _, err := before.pool.Exec(ctx, `ALTER TABLE audit_logs RENAME TO damaged; ALTER TABLE users RENAME password_hash TO other`); err != nil {
		t.Fatal(err)
	}
	count := read(restored, `SELECT count(*) FROM audit_logs`)
	for _, mode := range []string{"audit", "accounts", "show"} {
		if out, err := run(mode, beforeName, restoredName, "x"); err == nil || strings.Contains(out, "hash-") {
			t.Errorf("%s of a damaged database: %v\n%s", mode, err, out)
		}
	}
	if read(restored, `SELECT count(*) FROM audit_logs`) != count {
		t.Error("a damaged log changed the restored one")
	}
	// A backup from before there was a log, or deleted users, and an API from before there were names in the log.
	if _, err := restored.pool.Exec(ctx, `DROP TABLE audit_logs; ALTER TABLE users DROP COLUMN deleted_at CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := before.pool.Exec(ctx, `ALTER TABLE damaged RENAME TO audit_logs; ALTER TABLE audit_logs DROP COLUMN target_name; ALTER TABLE users RENAME other TO password_hash; UPDATE users SET disabled = false WHERE id = 'boss'`); err != nil {
		t.Fatal(err)
	}
	must("show", beforeName, restoredName)
	must("accounts", beforeName, restoredName)
	must("audit", beforeName, restoredName, "old.sql.gz")
	if err := restored.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(restored, `SELECT count(*) FROM audit_logs`); got != "(7)" {
		t.Errorf("%s entries come into an older backup", got)
	}
	must("mark", "gone", restoredName, "daily-2.sql.gz")
	if got := read(restored, `SELECT detail FROM audit_logs WHERE target_id = 'gone'`); got != "(daily-2.sql.gz)" {
		t.Errorf("mark: %s", got)
	}
}
