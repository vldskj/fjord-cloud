#!/usr/bin/env bash
# Takes the etcd of one user cluster back to a backup, or undoes that. See README.md.
#
#   deploy/dev/kamaji/restore-cluster.sh <cluster ID> <backup file>
#   deploy/dev/kamaji/restore-cluster.sh --undo <cluster ID>    go back to the data from before, also after a failure
#   deploy/dev/kamaji/restore-cluster.sh --finish <cluster ID>  start the cluster when the backup was already in place
#
# It stops at the first thing that fails and says what to do. FJORD_KUBECTL is the kubectl command that reaches the
# cluster (default: kubectl).
set -euo pipefail

action=restore
case ${1:-} in --undo | --finish) action=${1#--}; shift ;; esac
id=${1:-} backup=${2:-}
if [[ ! $id =~ ^k8s-[a-z0-9-]+$ ]] ||
  { [[ $action == restore ]] && [[ $# != 2 || ! $backup =~ ^etcd-[0-9]{8}T[0-9]{6}Z\.db\.gz$ ]]; } ||
  { [[ $action != restore ]] && [[ $# != 1 ]]; }; then
  sed -n '4,6s/^# *//p' "$0" >&2
  exit 2
fi

read -ra kubectl <<<"${FJORD_KUBECTL:-kubectl}"
k() { "${kubectl[@]}" -n fjord-kubernetes "$@" </dev/null; } # so that it does not take the answer below
create() { "${kubectl[@]}" -n fjord-kubernetes create -f -; }

state="Nothing was changed."
trap 'code=$?; [[ $code == 0 ]] || printf "\nFAILED. %s\n" "$state" >&2' EXIT
trap 'exit 130' INT TERM

# run_job waits for a job and shows its log. "kubectl wait" would not notice one that failed. Each has a deadline.
run_job() {
  local result=
  for _ in $(seq "${POLLS:-180}"); do
    result=$(k get job "$1" -o 'jsonpath={.status.conditions[*].type}' || true)
    [[ " $result " == *" Complete "* || " $result " == *" Failed "* ]] && break
    sleep 5
  done
  k logs "job/$1" --all-containers --prefix || true
  [[ " $result " == *" Complete "* ]] && return
  echo "The job $1 did not complete (${result:-no result})." >&2
  return 1
}

# shell_job makes a job that runs the script of its input with one volume at /data.
shell_job() { # name claim readOnly
  { cat <<YAML; sed 's/^/              /'; } | create
apiVersion: batch/v1
kind: Job
metadata:
  name: $1
  namespace: fjord-kubernetes
spec:
  backoffLimit: 0
  activeDeadlineSeconds: 600
  template:
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      volumes:
        - name: data
          persistentVolumeClaim:
            claimName: $2
      containers:
        - name: run
          image: docker.io/library/haproxy:3.4.10-alpine
          securityContext:
            runAsUser: 0
          volumeMounts:
            - name: data
              mountPath: /data
              readOnly: $3
          command:
            - sh
            - -euc
            - |
YAML
}

# Until its pods are gone, a job from before could still move the data.
delete_jobs() {
  k delete job "$id-etcd-restore" "$id-etcd-undo" "$id-etcd-check" --ignore-not-found --cascade=foreground
}

stop_etcd() {
  k patch cronjob "$id-etcd-backup" -p '{"spec":{"suspend":true}}'
  k scale "sts/$id-etcd" --replicas=0
  k wait --for=delete "pod/$id-etcd-0" --timeout=3m
}

start_cluster() {
  k scale "sts/$id-etcd" --replicas=1
  k rollout status "sts/$id-etcd" --timeout=5m
  k delete pod -l "kamaji.clastix.io/name=$id" # the control plane starts afresh
  k patch cronjob "$id-etcd-backup" -p '{"spec":{"suspend":false}}'
  delete_jobs
}

k get "sts/$id-etcd" "cronjob/$id-etcd-backup" -o name >/dev/null
undo="Etcd of $id may be stopped. To go back to the data from before: $0 --undo $id"

case $action in
restore)
  delete_jobs
  # Before anything stops.
  shell_job "$id-etcd-check" "$id-etcd-backup" true <<SH
if [ ! -f "/data/$backup" ]; then echo "There is no $backup. There are:"; ls -1 /data; exit 1; fi
gzip -t "/data/$backup" || { echo "$backup is broken."; exit 1; }
echo "$backup is there and whole."
SH
  run_job "$id-etcd-check"
  echo
  echo "Cluster:  $id, project $(k get "sts/$id-etcd" -o 'jsonpath={.metadata.labels.fjord-cloud\.io/project}, made {.metadata.creationTimestamp}')"
  echo "Back to:  ${backup:5:4}-${backup:9:2}-${backup:11:2} ${backup:14:2}:${backup:16:2}:${backup:18:2} UTC. What changed in the cluster since is lost to it."
  echo "Its API is down meanwhile."
  read -rp "Type the cluster ID to go on: " answer || true
  if [[ ${answer:-} != "$id" ]]; then
    echo "That is not $id." >&2
    exit 1
  fi
  state=$undo
  stop_etcd
  sed "s/CLUSTER_ID/$id/g; s/BACKUP_FILE/$backup/g" "$(dirname "$0")/restore-cluster.yaml" | create
  run_job "$id-etcd-restore"
  state="The backup is in place, but the cluster is not up again. To go on: $0 --finish $id. $undo"
  start_cluster
  echo "Restored $id from $backup. Now delete the nodes of workers that are gone: see README.md."
  ;;
undo)
  state=$undo
  k logs "job/$id-etcd-restore" --all-containers --prefix || true
  delete_jobs
  stop_etcd
  shell_job "$id-etcd-undo" "data-$id-etcd-0" false <<'SH'
cd /data
rm -rf restored
if [ -e data.lost ]; then
  if [ -e data ]; then rm -rf data.undone; mv data data.undone; fi
  mv data.lost data
  echo "The data from before is back. What was in its place is data.undone."
elif [ -e data ]; then
  echo "The data from before was still in place."
else
  echo "There is neither data nor data.lost. Do not start etcd: it would begin empty."; exit 1
fi
SH
  run_job "$id-etcd-undo"
  start_cluster
  echo "$id has the data from before the restore."
  ;;
finish)
  state="Etcd of $id may be stopped. Only a restore whose job completed can be finished. Otherwise: $0 --undo $id"
  run_job "$id-etcd-restore"
  start_cluster
  echo "Restored $id. Now delete the nodes of workers that are gone: see README.md."
  ;;
esac
