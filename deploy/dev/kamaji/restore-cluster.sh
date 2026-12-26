#!/usr/bin/env bash
# Takes the etcd of one user cluster back to a backup. It stops at the first thing that fails, and says how things stand.
# See README.md.
#
#   deploy/dev/kamaji/restore-cluster.sh <cluster ID> <backup file>
#
# FJORD_KUBECTL is the kubectl command that reaches the cluster (default: kubectl).
set -euo pipefail

id=${1:-} backup=${2:-}
if [[ $# != 2 || ! $id =~ ^k8s-[a-z0-9-]+$ || ! $backup =~ ^etcd-[0-9TZ]+\.db\.gz$ ]]; then
  echo "usage: $0 <cluster ID, k8s-...> <backup file, etcd-....db.gz>" >&2
  exit 2
fi
read -ra kubectl <<<"${FJORD_KUBECTL:-kubectl}"
k() { "${kubectl[@]}" -n fjord-kubernetes "$@"; }

state="Nothing was changed."
trap 'code=$?; [[ $code == 0 ]] || echo "FAILED. $state" >&2' EXIT

job=$id-etcd-restore
k get "sts/$id-etcd" "cronjob/$id-etcd-backup" -o name
k delete job "$job" --ignore-not-found --cascade=foreground

state="etcd of $id may be stopped and its backups suspended. See \"When it stops\" in README.md."
k patch cronjob "$id-etcd-backup" -p '{"spec":{"suspend":true}}'
k scale "sts/$id-etcd" --replicas=0
k wait --for=delete "pod/$id-etcd-0" --timeout=3m
sed "s/CLUSTER_ID/$id/; s/BACKUP_FILE/$backup/" "$(dirname "$0")/restore-cluster.yaml" | k create -f -

# "kubectl wait" would not notice a job that failed. The job has a deadline, so one of the two comes.
result=
for _ in $(seq "${POLLS:-180}"); do
  result=$(k get job "$job" -o 'jsonpath={.status.conditions[*].type}' || true)
  [[ " $result " == *" Complete "* || " $result " == *" Failed "* ]] && break
  sleep 5
done
k logs "job/$job" --all-containers --prefix || true
if [[ " $result " != *" Complete "* ]]; then
  echo "The restore job did not complete (${result:-no result})." >&2
  exit 1
fi

state="The backup is in place, but the cluster is not up again. See \"When it stops\" in README.md."
k scale "sts/$id-etcd" --replicas=1
k rollout status "sts/$id-etcd" --timeout=5m
k delete pod -l "kamaji.clastix.io/name=$id" # the control plane starts afresh
k patch cronjob "$id-etcd-backup" -p '{"spec":{"suspend":false}}'
k delete job "$job"
echo "Restored $id from $backup. Now delete the nodes of workers that are gone: see README.md."
