#!/usr/bin/env bash
# Loads a database backup into a new database, or not at all. scripts/restore-db.sh runs it beside PostgreSQL, with
# PGHOST, PGUSER and PGPASSWORD set.
#
#   load-backup.sh <file.sql.gz> <new database>
#
# It does not print what is in the backup, which has password hashes: errors are only SQLSTATE codes with their line.
set -euo pipefail

file=$1 new=$2
fail() { echo "load-backup.sh: $*" >&2; exit 1; }
sql() { psql -X -v ON_ERROR_STOP=1 -v VERBOSITY=sqlstate "$@"; }

[ -f "$file" ] || fail "there is no $file"
gzip -t "$file" 2>/dev/null || fail "$file is damaged"
# A dump that was cut off would load without an error.
[ "$(gzip -dc "$file" | tail -n 20 | grep -c '^-- PostgreSQL database dump complete')" = 1 ] || fail "$file is not a complete dump"

sql -q -d postgres -c "CREATE DATABASE \"$new\" TEMPLATE template0" >/dev/null || fail "cannot make the database $new"
# -1 is one transaction: all of it or nothing. psql ends with 0 after errors unless ON_ERROR_STOP is set.
if ! gzip -dc "$file" | sql -q -1 -d "$new" -f - >/dev/null; then
  sql -q -d postgres -c "DROP DATABASE \"$new\"" >/dev/null || true
  fail "$file could not be loaded; the running database was not changed"
fi
sql -At -d "$new" -c "SELECT 'loaded: ' || (SELECT count(*) FROM projects) || ' projects, ' || (SELECT count(*) FROM virtual_machines) || ' VMs'"
