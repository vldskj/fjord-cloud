#!/usr/bin/env bash
# Brings into a restored database what must not go back in time with it. scripts/restore-db.sh runs it beside PostgreSQL,
# with PGUSER set and, elsewhere, PGHOST and PGPASSWORD.
#
#   carry-over.sh show <before> <restored>              whose account differs, and how; "!" begins what is about all
#   carry-over.sh accounts <before> <restored>          give nobody more than they had before the restore
#   carry-over.sh audit <before> <restored> <backup>    add the audit log since the backup, and the restore itself
#   carry-over.sh mark <before> <restored> <backup>     only the restore itself
#
# It does not print password hashes: errors are only SQLSTATE codes with their line. All of a command is done, or nothing.
set -euo pipefail

mode=$1 before=$2 restored=$3 backup=${4:-}
sql() { psql -X -q -At -v ON_ERROR_STOP=1 -v VERBOSITY=sqlstate "$@"; }

# with <query of before> <SQL to make a table for it, ending with COPY> <SQL>
with() {
  {
    echo 'SET client_min_messages = warning; BEGIN;'
    echo "$2 FROM STDIN;"
    # Without its end nothing is committed.
    PGOPTIONS='-c default_transaction_read_only=on' sql -d "$before" -c "COPY ($1) TO STDOUT" </dev/null || { printf '%s\n' '\.' 'ROLLBACK;'; exit 1; }
    echo '\.'
    printf '%s\n' "$3" 'COMMIT;'
  } | sql -d "$restored" -v before="$before" -v backup="$backup" -f -
}

# An older backup has no such column.
deleted="to_jsonb(u) ->> 'deleted_at' IS NOT NULL"
accounts="SELECT u.id, u.password_hash, u.must_change_password, u.role = 'admin', u.disabled, $deleted, u.created_at,
  ARRAY(SELECT project_id FROM project_members WHERE user_id = u.id) FROM users u"
# An account made at another time is another one, as in a database that was made anew.
into="CREATE TEMP TABLE was (id text, password_hash text, must_change boolean, admin boolean, disabled boolean, deleted boolean, created_at timestamptz, projects text[]);
CREATE TEMP VIEW pairs AS SELECT u.id, u.password_hash AS now_hash, u.role = 'admin' AS now_admin, u.disabled AS now_disabled, $deleted AS now_deleted, was.*
  FROM users u JOIN was AS was (was_id, password_hash, must_change, admin, disabled, deleted, created_at, projects) ON was_id = u.id AND was.created_at = u.created_at;
CREATE TEMP VIEW others AS SELECT u.id FROM users u JOIN was ON was.id = u.id AND was.created_at <> u.created_at;
COPY was"

# As the API makes it; an older backup has none.
log="CREATE TABLE IF NOT EXISTS audit_logs (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(),
  user_id text NOT NULL DEFAULT '', project_id text NOT NULL DEFAULT '', project_name text NOT NULL DEFAULT '', action text NOT NULL,
  target_id text NOT NULL DEFAULT '', status int NOT NULL DEFAULT 0, error_code text NOT NULL DEFAULT '', count int NOT NULL DEFAULT 1);
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS detail text NOT NULL DEFAULT '';
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS target_name text NOT NULL DEFAULT '';"
mark="INSERT INTO audit_logs (action, target_id, status, detail) SELECT 'database restore', :'before', 200, :'backup'
  WHERE NOT EXISTS (SELECT 1 FROM audit_logs WHERE action = 'database restore' AND target_id = :'before');"

case "$mode" in
  show)
    with "$accounts" "$into" "
SELECT id || ': ' || what FROM (
  SELECT id, 1 AS n, 'was deleted' AS what FROM pairs WHERE deleted AND NOT now_deleted
  UNION ALL SELECT id, 2, 'was disabled' FROM pairs WHERE disabled AND NOT deleted AND NOT now_disabled
  UNION ALL SELECT id, 3, 'had another password' FROM pairs WHERE password_hash <> now_hash AND NOT deleted
  UNION ALL SELECT id, 4, 'was not an admin' FROM pairs WHERE now_admin AND NOT admin
  UNION ALL SELECT p.id, 5, 'was not a member of ' || m.project_id FROM pairs p JOIN project_members m ON m.user_id = p.id WHERE m.project_id <> ALL (p.projects)
  UNION ALL SELECT id, 6, 'was not disabled (stays disabled)' FROM pairs WHERE now_disabled AND NOT disabled
  UNION ALL SELECT id, 7, 'was an admin (stays a user)' FROM pairs WHERE admin AND NOT now_admin AND NOT deleted
  UNION ALL SELECT p.id, 8, 'was a member of ' || project || ' (is not added)' FROM pairs p, unnest(p.projects) project
    WHERE EXISTS (SELECT 1 FROM projects WHERE projects.id = project) AND NOT EXISTS (SELECT 1 FROM project_members m WHERE m.user_id = p.id AND m.project_id = project)
  UNION ALL SELECT u.id, 9, 'is only in the backup (stays as it is)' FROM users u WHERE u.id NOT IN (SELECT id FROM was)
  UNION ALL SELECT id, 0, 'is another account than before, with the same ID (gets disabled)' FROM others
) differences ORDER BY id, n, what;
SELECT id || ': is not in the backup (is gone)' FROM was WHERE NOT deleted AND id NOT IN (SELECT id FROM users) ORDER BY id;
SELECT '!no admin could log in with what they had before the restore' WHERE NOT EXISTS (
  SELECT 1 FROM users u LEFT JOIN pairs p USING (id) WHERE u.role = 'admin' AND NOT u.disabled AND u.id NOT IN (SELECT id FROM others) AND (p.id IS NULL OR p.admin AND NOT p.disabled AND NOT p.deleted));"
    ;;
  accounts)
    with "$accounts" "$into" "
UPDATE users u SET disabled = u.disabled OR p.disabled OR p.deleted, role = CASE WHEN p.admin THEN u.role ELSE 'user' END,
  password_hash = CASE WHEN p.deleted THEN u.password_hash ELSE p.password_hash END, must_change_password = CASE WHEN p.deleted THEN u.must_change_password ELSE p.must_change END
  FROM pairs p WHERE p.id = u.id;
UPDATE users SET disabled = true WHERE id IN (SELECT id FROM others);
DELETE FROM project_members m USING pairs p WHERE p.id = m.user_id AND m.project_id <> ALL (p.projects);
DO \$\$ BEGIN IF NOT EXISTS (SELECT 1 FROM users WHERE role = 'admin' AND NOT disabled) THEN RAISE 'no admin is left'; END IF; END \$\$;"
    ;;
  audit)
    # An entry is written again when what it tells of ends or happens once more. After an earlier restore the same
    # entries have other numbers.
    nth='row_number() OVER (PARTITION BY at, user_id, action ORDER BY id) AS nth'
    columns="at, user_id, project_id, project_name, action, target_id, status, error_code, count, detail"
    # An older API made no target_name.
    with "SELECT id, $columns, COALESCE(to_jsonb(l) ->> 'target_name', '') FROM audit_logs l" "$log CREATE TEMP TABLE carried (LIKE audit_logs); COPY carried (id, $columns, target_name)" "
CREATE TEMP TABLE pairs AS SELECT c.id AS theirs, a.id AS ours
  FROM (SELECT id, at, user_id, action, $nth FROM carried) c LEFT JOIN (SELECT id, at, user_id, action, $nth FROM audit_logs) a USING (at, user_id, action, nth)
  WHERE NOT EXISTS (SELECT 1 FROM audit_logs WHERE action = 'database restore' AND target_id = :'before');
UPDATE audit_logs a SET target_id = c.target_id, status = c.status, error_code = c.error_code, count = c.count, detail = c.detail, target_name = c.target_name
  FROM carried c JOIN pairs ON theirs = c.id WHERE ours = a.id;
INSERT INTO audit_logs ($columns, target_name) SELECT $columns, target_name FROM carried WHERE id IN (SELECT theirs FROM pairs WHERE ours IS NULL) ORDER BY id;
$mark"
    ;;
  mark) printf '%s\n' 'SET client_min_messages = warning;' "$log" "$mark" | sql -d "$restored" -v before="$before" -v backup="$backup" -f - ;;
  *) sed -n '2,12s/^# \{0,1\}//p' "$0" >&2; exit 1 ;;
esac
