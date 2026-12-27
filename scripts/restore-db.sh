#!/usr/bin/env bash
# Puts a backup of the database back on the kvirt cluster. Read docs/database-restore.md first.
#
#   ./scripts/restore-db.sh list            the backups there are
#   ./scripts/restore-db.sh check <file>    try whether the backup loads, beside the running database, and count its rows
#   ./scripts/restore-db.sh start <file>    stop the console, load the backup and start the API read only
#   ./scripts/restore-db.sh targets         what the API would change in the cluster, from its log
#   ./scripts/restore-db.sh look            the same from the start, after a change to the database
#   ./scripts/restore-db.sh disks           volumes and VMs whose disk in the database is not the one in the cluster
#   ./scripts/restore-db.sh finish          let the API do all that and give the console back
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
backup_file() { s get deploy fjord-api -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/restored-backup}'; }
# A finish that has begun may have changed the cluster, so it can only be gone on with.
finishing() {
  local mark
  mark=$(s get deploy fjord-api -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/restore-finishing}') || fail "cannot tell whether finish has begun"
  [ -n "$mark" ]
}
not_finishing() { ! finishing || fail "finish has begun and may have changed the cluster already; go on with: $0 finish"; }
# Whether fjord is the restored database and $1 the one from before. A start that was cut off may not have come to
# that, and an undo that was may have put $1 back.
swapped() {
  local file
  [ -n "$1" ] || return 1
  ! is_database "fjord_restored_${1#fjord_before_}" || return 1
  ! is_database "$1" || return 0
  file=$(backup_file) || fail "cannot tell whether the database was restored"
  [ -n "$file" ]
}
carry() { s exec -i deploy/fjord-postgres -- env PGUSER=fjord bash -s -- "$@" <scripts/lib/carry-over.sh; }
held() { [ "$(holder)" = "$mark" ] || fail "no restore is under way"; }

helper=fjord-postgres-restore
# list and check have another, so that they do not take away the one of a restore.
other_helper() { helper=fjord-postgres-check; }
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

# Beside PostgreSQL itself.
server_sql() { s exec deploy/fjord-postgres -- psql -X -q -At -v ON_ERROR_STOP=1 -U fjord -d postgres "$@"; }
is_database() {
  local count
  count=$(server_sql -c "SELECT count(*) FROM pg_database WHERE datname = '$1'") || fail "cannot tell which databases there are"
  [ "$count" = 1 ]
}

# Who is connected to these databases besides the API, one a line. Not what they do there, which may hold data.
others() { # <database>...
  local ips names
  ips=$(s get pods -l app.kubernetes.io/name=fjord-api -o 'jsonpath={range .items[*]}{.status.podIP}{" "}{end}') || fail "cannot tell which sessions are the API's"
  names=$(printf "'%s'," "$@")
  server_sql -c "SELECT format('pid %s on %s: %s from %s, since %s UTC', pid, datname, coalesce(nullif(application_name, ''), 'no name'),
      coalesce(host(client_addr), 'its own pod'), to_char(backend_start AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS'))
    FROM pg_stat_activity WHERE backend_type = 'client backend' AND datname IN (${names%,})
      AND NOT coalesce(host(client_addr) = ANY (string_to_array('$ips', ' ')), false) ORDER BY backend_start" ||
    fail "cannot tell who is connected to the database"
}
# PostgreSQL neither copies nor renames a database that somebody is connected to. This is for before anything is stopped.
nobody_else() { # <database>...
  local who
  who=$(others "$@") || exit 1
  [ -z "$who" ] || fail "nothing was changed, as somebody else is connected to the database:
$who
End that where it runs, or wait for it if it is a backup (pg_dump), and try again."
}

# A full volume would stop the running database too. $2 is how many databases of the backup's size have to fit.
has_room() {
  local plain now left one
  plain=$(s exec "$helper" -- sh -c "gzip -dc '/backup/$1' | wc -c") || fail "cannot read $1"
  now=$(server_sql -c "SELECT pg_database_size('fjord')")
  left=$(s exec deploy/fjord-postgres -- df -Pk /var/lib/postgresql/data | awk 'NR == 2 {print $4 * 1024}')
  [[ "$plain" =~ ^\ *[0-9]+$ && "$now" =~ ^[0-9]+$ && "$left" =~ ^[0-9]+$ ]] || fail "cannot tell how much room is left for the database"
  one=$((plain * 2 > now ? plain * 2 : now)) # with indexes
  [ $((one * $2 + 1073741824)) -lt "$left" ] || fail "the database's volume has $((left / 1048576)) MiB left, and this needs $(((one * $2 + 1073741824) / 1048576))"
}

# An API from before FJORD_READ_ONLY would ignore it and change the cluster at once.
knows_read_only() {
  local commit
  commit=$(s get deploy fjord-api -o 'jsonpath={.spec.template.spec.containers[?(@.name=="api")].image}')
  commit=${commit##*:}
  git cat-file -e "$commit^{commit}" 2>/dev/null || fail "cannot tell whether the running API, $commit, can be read only; fetch that commit"
  git grep -q '"FJORD_READ_ONLY"' "$commit" -- backend/internal/config/config.go || fail "the running API, $commit, does not know FJORD_READ_ONLY and would change the cluster at once"
}

stop_console() {
  s patch cronjob fjord-postgres-backup --type=merge -p '{"spec":{"suspend":true}}' >/dev/null
  s scale deploy/fjord-web --replicas=0 >/dev/null
  stop_api
}

stop_api() {
  s scale deploy/fjord-api --replicas=0 >/dev/null
  # The API finishes changes under way first.
  local _ pods
  for _ in $(seq 1 90); do
    pods=$(s get pods -l app.kubernetes.io/name=fjord-api -o name) || fail "cannot tell whether the API has stopped"
    [ -n "$pods" ] || return 0
    sleep "${FJORD_POLL_SECONDS:-2}"
  done
  fail "the API does not stop"
}

start_api() {
  s set env deploy/fjord-api -c api FJORD_READ_ONLY=on >/dev/null
  s scale deploy/fjord-api --replicas=1 >/dev/null
  api_is_up || fail "the console stays off. When that is solved, go on with: $0 look"
}

# Rather too much than too little: a word after "password" may go as well.
without_secrets() {
  local name='(password|passwd|secret|token|bearer)' gap="[\\\"']*[=: ]+"
  sed -E "s#://.*@#://***@#g; s#authorization.*#authorization ***#Ig
    s#$name($gap$name)*$gap(\\\\?\"[^\"]*\"?|'[^']*'?|[^ ,;}]+)#\1 ***#Ig; s#\\\$2[aby]\\\$[^ ]+#***#g"
}

# Says why, when the API does not start. What it logs has no secrets, and what looks like one is taken out all the same.
api_is_up() {
  local who
  ! s rollout status deploy/fjord-api --timeout=300s || return 0
  echo "The API does not start. Its pod, and the last it said:" >&2
  {
    s get pods -l app.kubernetes.io/name=fjord-api -o 'jsonpath={range .items[*]}{range .status.initContainerStatuses[*]}{.name}: {.state}{"\n"}{end}{range .status.containerStatuses[*]}{.name}: restarted {.restartCount} times, {.state}{"\n"}{end}{end}' || true
    s logs deploy/fjord-api -c backup --tail=3 2>/dev/null || true
    # One that just started again has said nothing yet.
    s logs deploy/fjord-api -c api --previous --tail=5 2>/dev/null || s logs deploy/fjord-api -c api --tail=5 || true
  } | without_secrets | sed 's/^/  /' >&2
  who=$(others fjord) || return 1
  [ -z "$who" ] || printf 'Connected to the database:\n%s\n' "$who" >&2
  return 1
}

# Both renames or none. PostgreSQL refuses them while anything is connected to either, and somebody may have come since
# the API was stopped. They are waited for, about 3 minutes, and not cut off: PostgreSQL takes 5 seconds to refuse.
swap() { # what is fjord now gets the name $1, and $2 becomes fjord; $3 is how to go on when that is not possible
  local _ said who='' told='' left
  for _ in $(seq 1 "${FJORD_WAIT_ROUNDS:-25}"); do
    if said=$(admin_sql -1 -c "ALTER DATABASE fjord RENAME TO \"$1\"" -c "ALTER DATABASE \"$2\" RENAME TO fjord" 2>&1); then return; fi
    if [[ "$said" != *"is being accessed by other users"* ]]; then
      # The connection may have been cut before or after the renames, or PostgreSQL may still be at them.
      for _ in 1 2 3 4; do
        sleep "${FJORD_POLL_SECONDS:-2}"
        left=$(server_sql -c "SELECT count(*) FROM pg_database WHERE datname = '$2'") || left=
        [ "$left" != 0 ] || return 0
      done
      [ "$left" = 1 ] || fail "it is not known which database is in place now, and the console stays off: $said
Go on with: $0 look"
      break
    fi
    who=$(others fjord "$2") || exit 1
    if [ -n "$who" ] && [ "$who" != "$told" ]; then
      printf 'waiting for who is connected to the database:\n%s\n' "$who"
      told=$who
    fi
    sleep "${FJORD_POLL_SECONDS:-2}"
  done
  fail "the databases could not get their new names, so the console stays off: $said
$3"
}

list() {
  other_helper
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
  other_helper
  checked=fjord_check_$(date -u +%Y%m%d%H%M%S)
  trap 'admin_sql -c "SET client_min_messages = warning" -c "DROP DATABASE IF EXISTS \"$checked\"" || echo "the database $checked is still there; drop it" >&2; helper_down' EXIT
  helper_up
  has_room "$file" 1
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
  knows_read_only
  nobody_else fjord fjord_look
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
  has_room "$file" 2 # itself and the copy that the API looks at
  stop_console
  s annotate deploy/fjord-api fjord-cloud.io/database-before-restore- fjord-cloud.io/restore-finishing- fjord-cloud.io/restored-backup- >/dev/null # of an earlier restore
  now=$(date -u +%Y%m%d%H%M%S)
  s exec -i "$helper" -- bash -s -- "/backup/$file" "fjord_restored_$now" <scripts/lib/load-backup.sh
  # Everybody has to log in again. An older backup may have no such table.
  admin_sql -d "fjord_restored_$now" -c "DO \$\$ BEGIN IF to_regclass('public.sessions') IS NOT NULL THEN TRUNCATE sessions; END IF; END \$\$"
  # First where to go back to: undo works whether or not the names were changed.
  s annotate deploy/fjord-api "fjord-cloud.io/database-before-restore=fjord_before_$now" "fjord-cloud.io/restored-backup=$file" >/dev/null
  swap "fjord_before_$now" "fjord_restored_$now" "The database is the one from before. Give the console back with: $0 finish
Then end that session and begin again with: $0 start $file
What was loaded stays until you delete it: ${FJORD_KUBECTL:-kubectl} -n fjord-system exec deploy/fjord-postgres -- psql -U fjord -d postgres -c 'DROP DATABASE \"fjord_restored_$now\"'"
  echo "the database from before is fjord_before_$now now"
  start_api
  trap helper_down EXIT
  targets
}

# The last thing the API said about how complete its list is; empty before it has looked. Only what begins a message
# counts, as others may have the same words in them.
said='^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} read only: '
summary() { s logs deploy/fjord-api -c api --tail=-1 | grep -E "${said}the list is " | sed -E "s#$said##" | tail -n 1 || true; }
complete() { [[ "$1" == 'the list is complete: '* ]]; }
read_only() {
  local value
  value=$(s get deploy fjord-api -o 'jsonpath={.spec.template.spec.containers[?(@.name=="api")].env[?(@.name=="FJORD_READ_ONLY")].value}') || fail "cannot tell whether the API is read only"
  [ "$value" = on ]
}

targets() {
  local _ last
  held
  not_finishing
  read_only || fail "the API is not read only; make the list with: $0 look"
  echo "waiting until the API has looked at everything, which takes over a minute"
  for _ in $(seq 1 90); do
    last=$(summary)
    ! complete "$last" || break
    sleep "${FJORD_POLL_SECONDS:-2}"
  done
  s logs deploy/fjord-api -c api --tail=-1 | grep -E "${said}would " || true
  echo "== disks"
  disks
  echo "== ${last:-the API has not looked at everything yet; see its log}" | sed 's/ || cannot be done: /\n== cannot be done, as what it needs is gone or does not work:\n   /; s/ | /\n   /g'
  complete "$last" || fail "this list is not complete; look at the API's log"
  echo "Now read docs/database-restore.md on what these mean. finish does all of it, and what it deletes is gone for good."
}

# The API works on a copy of the database, so it does not see what was changed since it started.
look() {
  held
  not_finishing
  nobody_else fjord fjord_look
  stop_api
  start_api
  targets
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

# The backup has the accounts as they were then. This asks what to do about it, and sets accounts to the answer.
ask_accounts() { # <the database from before>
  local differences line
  accounts=leave
  if ! is_database "$1" || ! differences=$(carry show "$1" fjord); then
    echo "The accounts cannot be compared with those from before the restore. If only the connection failed, stop and try again."
    echo "Else whoever was disabled, deleted or got another password since the backup can log in as they could then."
    read -rp "Type leave to go on with the accounts of the backup: " answer
    [ "$answer" = leave ] || fail "nothing was changed"
    return
  fi
  [ -n "$differences" ] || return 0
  echo "Accounts that were otherwise before the restore:"
  while IFS= read -r line; do echo "  ${line#!}"; done <<<"$differences"
  if [[ $'\n'"$differences" == *$'\n!'* ]]; then
    read -rp "So they can only stay as they are in the backup. Type leave for that: " answer
  else
    echo "carry takes from them what they did not have: who was disabled, deleted or another gets disabled, and passwords, roles and"
    echo "projects do not go back. leave keeps the accounts of the backup."
    read -rp "Type carry or leave: " answer
    [ "$answer" != carry ] || accounts=carry
  fi
  [ "$answer" = "$accounts" ] || fail "nothing was changed"
}

# The log goes on where it was, with the restore in it. A damaged one must not keep the rest from being used.
carry_log() { # <the database from before>
  local file
  file=$(backup_file) || file=
  if is_database "$1"; then
    if carry audit "$1" fjord "$file"; then return; fi
    sleep "${FJORD_POLL_SECONDS:-2}" # the connection may only have been cut
    if carry audit "$1" fjord "$file"; then return; fi
  fi
  echo "The audit log since the backup could not be added. Save it from $1 before you delete that database." >&2
  carry mark "$1" fjord "$file" || echo "The audit log does not say that there was a restore." >&2
}

finish() {
  local resume old last answer accounts=leave
  held
  old=$(before)
  if finishing; then
    echo "going on with the finish that has begun"
  elif read_only; then
    # The database may have been changed since the last look.
    echo "looking once more"
    look
    last=$(summary)
    complete "$last" || fail "the API has not looked at everything; see: $0 targets"
    if [[ "$last" == *' || cannot be done: '* ]]; then
      read -rp "docs/database-restore.md says what to do afterwards about what cannot be done. Type yes when you have read that: " answer
      [ "$answer" = yes ] || fail "nothing was changed"
    fi
    ! swapped "$old" || ask_accounts "$old"
    read -rp "The API will do that now, and what it deletes is gone for good. Type finish to go on: " answer
    [ "$answer" = finish ] || fail "nothing was changed"
    ! swapped "$old" || nobody_else fjord # somebody may have come since the look
    # The API that runs has a copy, so nothing uses these yet.
    [ "$accounts" = leave ] || carry accounts "$old" fjord || fail "the accounts could not be changed; the console stays off"
  elif [ -n "$old" ] && is_database "$old"; then
    fail "nobody has looked at what the restored database would change; see: $0 look"
  fi
  s annotate deploy/fjord-api --overwrite fjord-cloud.io/restore-finishing=true >/dev/null
  stop_api
  ! swapped "$old" || carry_log "$old"
  server_sql -c 'SET client_min_messages = warning' -c 'DROP DATABASE IF EXISTS fjord_look' ||
    echo "The copy fjord_look is still there. Nothing uses it; delete it when nobody is connected to it." >&2
  s set env deploy/fjord-api -c api FJORD_READ_ONLY- >/dev/null
  s scale deploy/fjord-api deploy/fjord-web --replicas=1 >/dev/null
  api_is_up || fail "go on when that is solved with: $0 finish"
  s rollout status deploy/fjord-web --timeout=60s
  s patch cronjob fjord-postgres-backup --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
  resume=$(flux get -o 'jsonpath={.metadata.annotations.fjord-cloud\.io/trial-resume}')
  [ "$resume" != true ] || flux patch --type=merge -p '{"spec":{"suspend":false}}' >/dev/null
  flux annotate fjord-cloud.io/trial- fjord-cloud.io/trial-resume- >/dev/null
  s annotate deploy/fjord-api fjord-cloud.io/restore-finishing- >/dev/null # last: start takes it away as well
  if [ -n "$old" ] && is_database "$old"; then
    echo "The database from before is still there as $old."
  fi
  ! swapped "$old" || echo "Everybody has to log in again."
  echo "The console is back."
}

undo() {
  local old
  held
  not_finishing
  old=$(before)
  [ -n "$old" ] || fail "no database was put aside; finish gives the console back"
  nobody_else fjord fjord_look "$old"
  trap helper_down EXIT
  helper_up
  stop_console
  if is_database "$old"; then
    s annotate deploy/fjord-api fjord-cloud.io/restored-backup- >/dev/null # see swapped
    swap "fjord_restored_$(date -u +%Y%m%d%H%M%S)" "$old" "The restored database is still in place. End that session and go on with: $0 undo"
  else
    echo "the database from before is in its place already"
  fi
  s annotate deploy/fjord-api fjord-cloud.io/database-before-restore- >/dev/null
  start_api
  targets
}

case "${1:-}" in
  list) list ;;
  check) check "${2:-}" ;;
  start) start "${2:-}" ;;
  targets) targets ;;
  look) look ;;
  disks) disks ;;
  finish) finish ;;
  undo) undo ;;
  *) sed -n '2,14s/^# \{0,1\}//p' "$0"; exit 1 ;;
esac
