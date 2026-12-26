#!/usr/bin/env bash
# Puts a backup of the database back on the kvirt cluster. Read docs/database-restore.md first.
#
#   ./scripts/restore-db.sh list            the backups there are
#   ./scripts/restore-db.sh check <file>    try whether the backup loads, beside the running database, and count its rows
#   ./scripts/restore-db.sh start <file>    stop the console, load the backup and start the API with cleanup off
#   ./scripts/restore-db.sh targets         what cleanup would delete from the cluster, from the API's log
#   ./scripts/restore-db.sh disks           volumes and VMs whose disk in the database is not the one in the cluster
#   ./scripts/restore-db.sh finish          turn cleanup on and give the console back
#   ./scripts/restore-db.sh undo            put back the database from before start; then finish as well
#
# FJORD_KUBECTL is the kubectl command that reaches the cluster (default: kubectl).
set -euo pipefail

cd "$(dirname "$0")/.."
read -ra kubectl <<<"${FJORD_KUBECTL:-kubectl}"
k() { "${kubectl[@]}" "$@"; }
s() { k -n fjord-system "$@"; }
flux() { k -n flux-system "$1" kustomizations.kustomize.toolkit.fluxcd.io fjord "${@:2}"; }
fail() { echo "restore-db.sh: $*" >&2; exit 1; }

# The same mark a branch trial leaves, so that kvirt.sh does not deploy meanwhile.
mark=database-restore
holder() { flux get -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/trial}'; }
before() { s get deploy fjord-api -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/database-before-restore}'; }
held() { [ "$(holder)" = "$mark" ] || fail "no restore is under way"; }

helper=fjord-postgres-restore
helper_up() {
  helper_down
  s apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $helper
  labels:
    app.kubernetes.io/name: fjord-postgres-backup # lets it reach the database, see deploy/dev/network-policies.yaml
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  activeDeadlineSeconds: 7200
  terminationGracePeriodSeconds: 0
  containers:
    - name: restore
      image: postgres:16-alpine
      command: ["sleep", "7200"]
      env:
        - {name: PGHOST, value: fjord-postgres}
        - {name: PGUSER, value: fjord}
        - name: PGPASSWORD
          valueFrom: {secretKeyRef: {name: fjord-postgres, key: POSTGRES_PASSWORD}}
      volumeMounts:
        - {name: backup, mountPath: /backup, readOnly: true}
  volumes:
    - name: backup
      persistentVolumeClaim: {claimName: fjord-postgres-backup, readOnly: true}
YAML
  s wait --for=condition=Ready "pod/$helper" --timeout=120s >/dev/null
}
helper_down() { s delete pod "$helper" --ignore-not-found --wait=true >/dev/null 2>&1 || true; }
admin_sql() { s exec -i "$helper" -- psql -X -q -At -v ON_ERROR_STOP=1 -v VERBOSITY=terse -d postgres "$@"; }

# An API from before FJORD_CLEANUP would ignore it and delete at once.
knows_cleanup() {
  local commit
  commit=$(s get deploy fjord-api -o 'jsonpath={.spec.template.spec.containers[?(@.name=="api")].image}')
  commit=${commit##*:}
  git cat-file -e "$commit^{commit}" 2>/dev/null || fail "cannot tell whether the running API, $commit, can keep cleanup off; fetch that commit"
  git grep -q '"FJORD_CLEANUP"' "$commit" -- backend/internal/config/config.go || fail "the running API, $commit, does not know FJORD_CLEANUP and would delete at once"
}

stop_console() {
  s patch cronjob fjord-postgres-backup --type=merge -p '{"spec":{"suspend":true}}' >/dev/null
  s scale deploy/fjord-web deploy/fjord-api --replicas=0 >/dev/null
  # The API finishes changes under way first.
  local _
  for _ in $(seq 1 90); do
    [ -n "$(s get pods -l app.kubernetes.io/name=fjord-api -o name)" ] || return 0
    sleep "${FJORD_POLL_SECONDS:-2}"
  done
  fail "the API does not stop"
}

start_api() {
  s set env deploy/fjord-api -c api FJORD_CLEANUP=off >/dev/null
  s scale deploy/fjord-api --replicas=1 >/dev/null
  s rollout status deploy/fjord-api --timeout=300s
}

# Both renames or none. It is refused while anything is connected to either.
swap() { # what is fjord now gets the name $1, and $2 becomes fjord
  admin_sql -1 -c "ALTER DATABASE fjord RENAME TO \"$1\"" -c "ALTER DATABASE \"$2\" RENAME TO fjord"
}

list() {
  trap helper_down EXIT
  helper_up
  s exec "$helper" -- sh -c 'cd /backup && ls -lh *.sql.gz' | awk '{print $NF, $5}'
}

is_backup() { [[ "$1" =~ ^[A-Za-z0-9._-]+\.sql\.gz$ ]] || fail "name one of the files of: $0 list"; }

# How many rows each table of a database has.
rows() {
  s exec -i "$helper" -- env PGOPTIONS='-c default_transaction_read_only=on' psql -X -q -At -F ' ' -v ON_ERROR_STOP=1 -d "$1" <<'SQL'
SELECT format('SELECT %L, count(*) FROM %I.%I', tablename, schemaname, tablename) FROM pg_tables WHERE schemaname = 'public' ORDER BY 1 \gexec
SQL
}

# It changes neither the running database nor the console.
check() {
  local file=${1:-} dir
  is_backup "$file"
  [ "$(holder)" != "$mark" ] || fail "a restore is under way" # and uses the same pod
  checked=fjord_check_$(date -u +%Y%m%d%H%M%S)
  trap 'admin_sql -c "SET client_min_messages = warning" -c "DROP DATABASE IF EXISTS \"$checked\"" || echo "the database $checked is still there; drop it" >&2; helper_down' EXIT
  helper_up
  s exec -i "$helper" -- bash -s -- "/backup/$file" "$checked" <scripts/lib/load-backup.sh
  dir=$(mktemp -d)
  rows "$checked" >"$dir/backup"
  rows fjord >"$dir/now"
  echo "rows by table: in the backup, now"
  join -a 1 -a 2 -e - -o 0,1.2,2.2 "$dir/backup" "$dir/now" | column -t
  rm -r "$dir"
}

start() {
  local file=${1:-} now resume answer
  is_backup "$file"
  [ -z "$(holder)" ] || fail "$(holder) holds the cluster"
  knows_cleanup
  echo "This stops the console on $(k config current-context 2>/dev/null || echo "the cluster") and goes back to $file."
  echo "Users, passwords, projects and records of what was made go back with it."
  read -rp "Type the name of the file to go on: " answer
  [ "$answer" = "$file" ] || fail "nothing was changed"

  resume=true
  [ "$(flux get -o 'jsonpath={.spec.suspend}')" != true ] || resume=false
  flux annotate "fjord-cloud.io/trial=$mark" "fjord-cloud.io/trial-resume=$resume" >/dev/null || fail "somebody just took the cluster"
  flux patch --type=merge -p '{"spec":{"suspend":true}}' >/dev/null
  trap 'helper_down; echo "It stopped halfway. See docs/database-restore.md on what to do now." >&2' EXIT
  helper_up
  stop_console
  s annotate deploy/fjord-api fjord-cloud.io/database-before-restore- >/dev/null # of an earlier restore
  now=$(date -u +%Y%m%d%H%M%S)
  s exec -i "$helper" -- bash -s -- "/backup/$file" "fjord_restored_$now" <scripts/lib/load-backup.sh
  swap "fjord_before_$now" "fjord_restored_$now"
  echo "the database from before is fjord_before_$now now"
  s annotate deploy/fjord-api "fjord-cloud.io/database-before-restore=fjord_before_$now" >/dev/null
  start_api
  trap helper_down EXIT
  targets
}

targets() {
  local log
  held
  log=$(s logs deploy/fjord-api -c api | grep 'cleanup is off' || true)
  printf '%s\n' "$log"
  grep -q 'looked at everything' <<<"$log" || fail "this list is not complete; look at the API's log"
  echo "== disks"
  disks
  echo "Now read docs/database-restore.md on what these mean. finish deletes what cleanup would delete, for good."
}

# It only reads, so it can be used at any time.
disks() {
  local dir
  dir=$(mktemp -d)
  s exec deploy/fjord-postgres -- env PGOPTIONS='-c default_transaction_read_only=on' \
    psql -X -U fjord -d fjord -v ON_ERROR_STOP=1 -At -F ' ' -c "SELECT 'volume', id, disk_generation FROM volumes
      UNION ALL SELECT 'vm', id, root_disk_generation FROM virtual_machines ORDER BY 1, 2" >"$dir/database"
  k -n fjord-vms get datavolumes,persistentvolumeclaims \
    -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}' >"$dir/cluster"
  k -n fjord-vms get virtualmachines \
    -o 'jsonpath={range .items[*]}{.metadata.name}{range .spec.template.spec.volumes[*]} {.dataVolume.name}{.persistentVolumeClaim.claimName}{end}{"\n"}{end}' >"$dir/used"
  awk -f scripts/lib/compare-disks.awk "$dir/database" "$dir/cluster" "$dir/used"
  rm -r "$dir"
}

finish() {
  local resume
  held
  s set env deploy/fjord-api -c api FJORD_CLEANUP- >/dev/null
  s scale deploy/fjord-api deploy/fjord-web --replicas=1 >/dev/null
  s rollout status deploy/fjord-api --timeout=300s
  s rollout status deploy/fjord-web --timeout=60s
  s patch cronjob fjord-postgres-backup --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
  resume=$(flux get -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/trial-resume}')
  [ "$resume" != true ] || flux patch --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
  flux annotate fjord-cloud.io/trial- fjord-cloud.io/trial-resume- >/dev/null
  resume=$(before)
  echo "The console is back.${resume:+ The database from before is still there as $resume.}"
}

undo() {
  local old
  held
  old=$(before)
  [ -n "$old" ] || fail "no database was put aside"
  trap helper_down EXIT
  helper_up
  [ "$(admin_sql -c "SELECT count(*) FROM pg_database WHERE datname = '$old'")" = 1 ] || fail "there is no database $old to go back to"
  stop_console
  swap "fjord_restored_$(date -u +%Y%m%d%H%M%S)" "$old"
  s annotate deploy/fjord-api fjord-cloud.io/database-before-restore- >/dev/null
  start_api
  targets
}

case "${1:-}" in
  list) list ;;
  check) check "${2:-}" ;;
  start) start "${2:-}" ;;
  targets) targets ;;
  disks) disks ;;
  finish) finish ;;
  undo) undo ;;
  *) sed -n '2,13s/^# \{0,1\}//p' "$0"; exit 1 ;;
esac
