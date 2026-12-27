#!/usr/bin/env bash
# Lists the database tables the API of a commit knows, without those it only measures into: a version that does not
# know them can leave them alone, and they are never empty. Their line ends with "-- measurements".
#
#   ./scripts/db-tables.sh <commit>
set -euo pipefail

git grep -hE 'CREATE TABLE IF NOT EXISTS [a-z_]+' "$1" -- 'backend/internal/store/*.go' ':!*_test.go' |
  sed -nE '/-- measurements$/d; s/.*CREATE TABLE IF NOT EXISTS ([a-z_]+).*/\1/p' | sort -u
