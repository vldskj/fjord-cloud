#!/usr/bin/env bash
# Tests scripts/restore-db.sh with PostgreSQL 16 in a container and a fake kubectl.
#
#   ENGINE=podman ./scripts/tests/restore-db.sh        (default: docker)
set -euo pipefail

cd "$(dirname "$0")/../.."
export ENGINE=${ENGINE:-docker} BOX=fjord-restore-test-$$ FJORD_POLL_SECONDS=0.2 FJORD_WAIT_ROUNDS=4
FAKE=$(mktemp -d)
export FAKE FJORD_KUBECTL="python3 $PWD/scripts/tests/fake-kubectl.py"
forget() { rm -f "${FAKE:?}/state.json" "${FAKE:?}/calls"; }
trap '"$ENGINE" rm -f "$BOX" >/dev/null; forget; rmdir "$FAKE"' EXIT
"$ENGINE" run -d --rm --name "$BOX" --tmpfs /var/lib/postgresql/data:size=512m -e POSTGRES_USER=fjord \
  -e POSTGRES_HOST_AUTH_METHOD=trust postgres:16-alpine >/dev/null
for _ in $(seq 1 60); do
  ! "$ENGINE" exec "$BOX" psql -h 127.0.0.1 -U fjord -qc 'SELECT 1' >/dev/null 2>&1 || break
  sleep 1
done

q() { "$ENGINE" exec -i "$BOX" psql -XqAt -v ON_ERROR_STOP=1 -U fjord "$@"; }
file=daily-1.sql.gz
fresh() { # [kind of backup]: a console that runs, and a backup from before the project "new"
  local d
  forget
  for d in $(q -d postgres -c "SELECT datname FROM pg_database WHERE datname LIKE 'fjord%'"); do
    q -d postgres -c "DROP DATABASE \"$d\" WITH (FORCE)"
  done
  q -d postgres -c 'CREATE DATABASE fjord'
  q -d fjord <<'SQL'
CREATE TABLE projects (id text PRIMARY KEY);
CREATE TABLE virtual_machines (id text PRIMARY KEY, status text, root_disk_generation int);
CREATE TABLE volumes (id text PRIMARY KEY, disk_generation int);
CREATE TABLE sessions (id text);
CREATE TABLE audit_logs (id int);
CREATE TABLE vm_usage (vm_id text);
CREATE TABLE vm_usage_rounds (at timestamptz);
INSERT INTO audit_logs VALUES (1);
INSERT INTO vm_usage VALUES ('v'), ('v');
INSERT INTO vm_usage_rounds VALUES (now());
CREATE TABLE users (id text PRIMARY KEY, password_hash text, must_change_password boolean, role text, disabled boolean, deleted_at timestamptz, created_at timestamptz);
CREATE TABLE project_members (user_id text, project_id text);
INSERT INTO projects VALUES ('old');
INSERT INTO users VALUES ('boss', 'h', false, 'admin', false, NULL, '2026-12-01'), ('minji', 'h', false, 'user', false, NULL, '2026-12-01');
SQL
  # As the cluster does it.
  sed -n '/^  backup.sh: |/,/^---/{/^    /s/^    //p;}' deploy/kvirt/backup.yaml |
    "$ENGINE" exec -i -e PGUSER=fjord "$BOX" sh -c "mkdir -p /backup; rm -f /backup/*; cat >/tmp/backup.sh; sh /tmp/backup.sh ${1:-daily} 120 >/dev/null; mv /backup/*.gz /backup/$file"
  q -d fjord -c "INSERT INTO projects VALUES ('new')"
  $FJORD_KUBECTL -n fjord-system scale deploy/fjord-api --replicas=1
}
sessions() { q -d postgres -c "SELECT pid FROM pg_stat_activity WHERE application_name = '$1'"; }
somebody() { # <database>: a session that stays until it is ended
  local _
  "$ENGINE" exec -d -e PGAPPNAME=measure "$BOX" psql -X -U fjord -d "$1" -c 'SELECT pg_sleep(600)' >/dev/null
  for _ in $(seq 1 50); do
    [ -z "$(sessions measure)" ] || return 0
    sleep 0.1
  done
  echo "measure did not connect"
  exit 1
}
gone() { q -d postgres -c "SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = '$1'" >/dev/null; }

failures=0
wrong() {
  echo "FAIL  $name: $*"
  sed 's/^/      | /' <<<"$out"
  failures=$((failures + 1))
}
restore() { # <answers> <command>...
  local answers=$1
  shift
  : >"$FAKE/calls"
  sed -i.old 's/"joined": true/"joined": false/; s/"cut": true/"cut": false/' "$FAKE/state.json" && rm "${FAKE:?}/state.json.old"
  code=0
  out=$(printf '%b' "$answers" | ./scripts/restore-db.sh "$@" 2>&1) || code=$?
}
ok() { [ "$code" = 0 ] || wrong "it failed"; }
refused() { [ "$code" != 0 ] || wrong "it went on"; }
says() { grep -qE -- "$1" <<<"$out" || wrong "it does not say: $1"; }
silent() { ! grep -qE -- "$1" <<<"$out" || wrong "it says: $1"; }
did_not() { ! grep -qE -- "$1" "$FAKE/calls" || wrong "it did: $1"; }
state() { grep -q -- "$1" "$FAKE/state.json" || wrong "the cluster is not $1 but $(cat "$FAKE/state.json")"; }
projects() {
  local now
  now=$(q -d fjord -c 'SELECT id FROM projects ORDER BY 1' | xargs)
  [ "$now" = "$1" ] || wrong "the projects are: $now"
}
names_measure() {
  local pid
  pid=$(sessions measure)
  [ -n "$pid" ] || wrong "it ended the session"
  says "$pid .*measure.*[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}"
}
begin() {
  restore "$file\n" start "$file"
  ok
}

for kind in daily before-start; do
  name="a $kind backup has no measurements, and check does not mind"
  fresh "$kind"
  restore '' check "$file"
  ok; says '^projects +1 +2$'; says '^vm_usage +0 +2$'; says '^vm_usage_rounds +0 +1$'
  says "^audit_logs +$([ "$kind" = daily ] && echo 1 || echo 0) +1\$"
done

name="start stops before the console when somebody is connected"
fresh
somebody fjord
restore "$file\n" start "$file"
refused; names_measure; did_not 'scale|patch|annotate'; projects "new old"
gone measure

name="the API's own session is not somebody else, and a restore goes through"
fresh
begin; projects old; state '"web": 0'
restore 'finish\n' finish
ok; projects old; state '"web": 1'; state '"suspend": false'

name="look stops before the API when somebody is connected"
fresh
begin
somebody fjord
restore '' look
refused; names_measure; did_not 'scale'
gone measure

name="look stops when somebody looks at the copy"
somebody fjord_look
restore '' look
refused; names_measure; did_not 'scale'
gone measure

name="finish stops before anything when somebody is connected"
somebody fjord
restore 'finish\n' finish
refused; names_measure; did_not 'scale|finishing=true'

name="undo stops when somebody is connected to either database"
restore '' undo
refused; names_measure; did_not 'scale|RENAME'
gone measure
somebody "$(q -d postgres -c "SELECT datname FROM pg_database WHERE datname LIKE 'fjord_before%'")"
restore '' undo
refused; names_measure; did_not 'scale|RENAME'
gone measure
restore '' undo
ok; projects "new old"
restore 'finish\n' finish
ok; projects "new old"; state '"web": 1'

name="start waits for who connects after the API was stopped"
fresh
FAKE_JOIN="15 fjord" restore "$file\n" start "$file"
ok; says 'latecomer'; projects old

name="start gives up when they stay, and finish gives the console back"
fresh
FAKE_JOIN="600 fjord" restore "$file\n" start "$file"
refused; says 'latecomer'; says 'restore-db.sh finish'; projects "new old"
says 'DROP DATABASE "?fjord_restored_'
restore '' finish # they are still there
ok; projects "new old"; state '"web": 1'
[ -n "$(sessions latecomer)" ] || wrong "it ended the session"
gone latecomer
begin; projects old

name="undo gives up when they stay, and can be done again"
FAKE_JOIN="600 fjord" restore '' undo
refused; says 'latecomer'; says 'restore-db.sh undo'; projects old
gone latecomer
restore '' undo
ok; projects "new old"

name="who connects while finish asks stops it before the accounts change"
fresh
begin
q -d "$(q -d postgres -c "SELECT datname FROM pg_database WHERE datname LIKE 'fjord_before%'")" -c "UPDATE users SET disabled = true WHERE id = 'minji'"
FAKE_JOIN="600 fjord" FAKE_JOIN_AT=" show " restore 'carry\nfinish\n' finish
refused; says 'latecomer'; did_not 'finishing=true'
[ "$(q -d fjord -c "SELECT disabled FROM users WHERE id = 'minji'")" = f ] || wrong "it changed the accounts"
gone latecomer
restore 'carry\nfinish\n' finish
ok; [ "$(q -d fjord -c "SELECT disabled FROM users WHERE id = 'minji'")" = t ] || wrong "it did not change the accounts"

name="a connection cut right after the renames is not taken for a restore that did not happen"
fresh
FAKE_CUT=once restore "$file\n" start "$file"
ok; projects old
FAKE_CUT=lost restore '' undo
refused; says 'restore-db.sh look'; silent 'still in place'; projects "new old"
restore '' look
ok

name="a finish that has begun goes on whoever is connected"
fresh
begin
$FJORD_KUBECTL -n fjord-system annotate deploy/fjord-api fjord-cloud.io/restore-finishing=true
somebody fjord
restore '' finish
ok; state '"web": 1'
gone measure

name="finish goes on when somebody has the copy that is not needed any more"
fresh
begin
$FJORD_KUBECTL -n fjord-system annotate deploy/fjord-api fjord-cloud.io/restore-finishing=true
FAKE_JOIN="600 fjord_look" restore '' finish
ok; says 'fjord_look'; state '"web": 1'
gone latecomer

name="an API that does not start is told of with its last words, without secrets"
fresh
begin
FAKE_JOIN="600 fjord" restore '' look
refused; says 'copy the database: .*accessed by other users'; silent 'hunter'; says 'latecomer'; says 'restore-db.sh look'
gone latecomer
restore '' look
ok

[ "$failures" = 0 ] || { echo "$failures checks failed"; exit 1; }
echo "all passed"
