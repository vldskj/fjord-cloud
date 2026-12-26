#!/usr/bin/env bash
# Takes the etcd of one user cluster back to a backup, or undoes that. See README.md.
#
#   restore-cluster.sh <cluster ID> <backup file>
#   restore-cluster.sh --undo <cluster ID> [folder]    go back to the data that the last restore replaced, or to a folder
#   restore-cluster.sh --finish <cluster ID>           start the cluster when the backup was already in place
#   restore-cluster.sh --list <cluster ID>             show the data folders in the cluster's volume
#   restore-cluster.sh --remove <cluster ID> <folder>  delete one of them
#
# Etcd uses the folder "data". What a restore replaces becomes data.before-<time>, and what an undo replaces
# data.undone-<time>. Nothing but --remove deletes any. The StatefulSet's annotation says to which folder --undo goes back:
# it is named after this one restore, so when the folder is not there, that restore has not moved anything.
#
# The script stops at the first thing that fails and says what to do. FJORD_KUBECTL is the kubectl command that reaches the
# cluster (default: kubectl).
set -euo pipefail

usage() {
  sed -n '4,8s/^# *//p' "$0" >&2
  exit 2
}
action=restore
case ${1:-} in --undo | --finish | --list | --remove) action=${1#--}; shift ;; esac
id=${1:-} what=${2:-}
[[ $id =~ ^k8s-[a-z0-9-]+$ ]] || usage
stamp='[0-9]{8}T[0-9]{6}Z'
case $action in
restore) [[ $# == 2 && $what =~ ^etcd-$stamp\.db\.gz$ ]] || usage ;;
undo) [[ $# == 1 || ($# == 2 && $what =~ ^data\.(before|undone)-$stamp$) ]] || usage ;;
remove) [[ $# == 2 && $what =~ ^(data\.before|data\.undone|restoring)-$stamp$ ]] || usage ;;
*) [[ $# == 1 ]] || usage ;;
esac

read -ra kubectl <<<"${FJORD_KUBECTL:-kubectl}"
k() { "${kubectl[@]}" -n fjord-kubernetes "$@" </dev/null; } # so that it does not take the answer to a question
create() { "${kubectl[@]}" -n fjord-kubernetes create -f -; }

now=$(date -u +%Y%m%dT%H%M%SZ)
note=fjord-cloud.io/restore-goes-back-to
state="Nothing was changed."
trap 'code=$?; [[ $code == 0 ]] || printf "\nFAILED. %s\n" "$state" >&2' EXIT
trap 'exit 130' INT TERM

fail() {
  echo "$*" >&2
  exit 1
}

# at shows the time in the name of a folder or file.
at() {
  local t=${1#*-}
  echo "${t:0:4}-${t:4:2}-${t:6:2} ${t:9:2}:${t:11:2}:${t:13:2} UTC"
}

confirm() {
  local answer=
  echo
  echo "Cluster:  $id, project $(k get "sts/$id-etcd" -o 'jsonpath={.metadata.labels.fjord-cloud\.io/project}, made {.metadata.creationTimestamp}')"
  printf '%s\n' "$@"
  read -rp "Type the cluster ID to go on: " answer || true
  [[ $answer == "$id" ]] || fail "That is not $id."
}

# run_job waits for a job and leaves its log in $log. "kubectl wait" would not notice one that failed. Each has a deadline.
run_job() {
  local result=
  for _ in $(seq "${POLLS:-180}"); do
    result=$(k get job "$1" -o 'jsonpath={.status.conditions[*].type}' || true)
    [[ " $result " == *" Complete "* || " $result " == *" Failed "* ]] && break
    sleep 5
  done
  log=$(k logs "job/$1" --all-containers || true)
  printf '%s\n' "$log"
  [[ " $result " == *" Complete "* ]] || fail "The job $1 did not complete (${result:-no result})."
}

# shell_job runs the script of its input with one volume at /data. A volume may be for one node only, so it goes to the one
# where etcd runs.
shell_job() { # name claim readOnly
  local node
  node=$(k get pod "$id-etcd-0" --ignore-not-found -o 'jsonpath={.spec.nodeName}')
  { cat <<YAML; sed 's/^/              /'; } | create >/dev/null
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
      ${node:+nodeName: $node}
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
  run_job "$1"
}

# Until its pods are gone, a job from before could still move the data.
delete_jobs() {
  k delete job "$id"-etcd-{restore,undo,look,check,remove} --ignore-not-found --cascade=foreground
}

# look lists the folders of the volume in $folders, "<KB> KB  <name>" each.
look() {
  shell_job "$id-etcd-look" "data-$id-etcd-0" true <<'SH'
cd /data
for d in data data.* restoring-*; do
  if [ -e "$d" ]; then echo "$(du -sk "$d" | cut -f1) KB  $d"; fi
done
echo "$(df -Pk . | awk 'NR == 2 { print $4 }') KB  free"
SH
  folders=$log
}
there() { grep -q " KB  $1\$" <<<"$folders"; }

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
  # All that can be known before anything stops.
  delete_jobs
  shell_job "$id-etcd-check" "$id-etcd-backup" true <<SH
if [ ! -f "/data/$what" ]; then echo "There is no $what. There are:"; ls -1 /data; exit 1; fi
gzip -t "/data/$what" || { echo "$what is broken."; exit 1; }
echo "$what is whole and unpacks to \$(( \$(gzip -dc "/data/$what" | wc -c) / 1024 )) KB."
SH
  size=$(sed -n 's/.* unpacks to \([0-9]*\) KB\.$/\1/p' <<<"$log")
  look
  there data || fail "Etcd of $id has no data now: a restore was interrupted. First: $0 --undo $id"
  # The restored copy can be larger than the file, and etcd makes two logs of 64 MB with it.
  need=$((size * 2 + 131072))
  free=$(sed -n 's/^\([0-9]*\) KB  free$/\1/p' <<<"$folders")
  volume=$(k get pvc "data-$id-etcd-0" -o 'jsonpath={.spec.resources.requests.storage}')
  if [[ $volume =~ ^([0-9]+)Gi$ ]]; then # NFS would give more than that
    left=$((BASH_REMATCH[1] * 1048576 - $(awk '/ KB  / && $3 != "free" { n += $1 } END { print n + 0 }' <<<"$folders")))
    ((left >= free)) || free=$left
  fi
  ((free >= need)) || fail "The volume has room for $free KB, and this takes up to $need KB. Of the folders above, delete one that nobody needs any more: $0 --remove $id <folder>"
  confirm "Back to:  $(at "${what%.db.gz}"), the time of the backup. What changed in the cluster since is lost to it." \
    "Its API is down meanwhile. The data of now is kept as data.before-$now."
  k annotate "sts/$id-etcd" "$note=data.before-$now" --overwrite
  state=$undo
  stop_etcd
  sed "s/CLUSTER_ID/$id/g; s/BACKUP_FILE/$what/g; s/RESTORE_TIME/$now/g" "$(dirname "$0")/restore-cluster.yaml" | create
  run_job "$id-etcd-restore"
  state="The backup is in place, but the cluster is not up again. To go on: $0 --finish $id. $undo"
  start_cluster
  echo "Restored $id from $what. Now delete the nodes of workers that are gone: see README.md."
  echo "To go back to the data from before: $0 --undo $id"
  ;;
undo)
  state=$undo
  k logs "job/$id-etcd-restore" --all-containers || true
  delete_jobs
  look
  to=${what:-$(k get "sts/$id-etcd" -o "jsonpath={.metadata.annotations.${note//./\\.}}")}
  if [[ -n $to ]] && there "$to"; then
    confirm "Back to:  the data as it was at $(at "$to"), the folder $to. What changed since is lost to the cluster." \
      "Its API is down meanwhile. The data of now is kept as data.undone-$now."
    k annotate "sts/$id-etcd" "$note=$to" --overwrite
    stop_etcd
    shell_job "$id-etcd-undo" "data-$id-etcd-0" false <<SH
cd /data
if [ -e data ]; then mv data "data.undone-$now"; fi
mv "$to" data
echo "Etcd has the data of $to again."
SH
    start_cluster
    echo "$id has the data of $to. If that was wrong: $0 --undo $id data.undone-$now"
  elif [[ -n $what ]]; then
    fail "There is no $what."
  elif there data; then
    confirm "No data was moved by the last restore, or it was undone already. The data stays as it is." "Etcd is started if it is stopped, and the control plane starts afresh."
    start_cluster
    echo "$id runs with the data that it had."
  else
    fail "There is neither data nor ${to:-a folder to go back to}. Do not start etcd: it would begin empty. Choose a folder above: $0 --undo $id <folder>"
  fi
  ;;
finish)
  state="Only a restore whose job completed can be finished. $undo"
  k get job "$id-etcd-restore" -o name >/dev/null || fail "There is no restore of $id to finish."
  run_job "$id-etcd-restore"
  start_cluster
  echo "Restored $id. Now delete the nodes of workers that are gone: see README.md."
  ;;
list)
  k delete job "$id-etcd-look" --ignore-not-found --cascade=foreground
  look
  k delete job "$id-etcd-look"
  ;;
remove)
  [[ -z $(k get job "$id-etcd-restore" "$id-etcd-undo" --ignore-not-found -o name) ]] || fail "A restore or undo of $id is not finished."
  delete_jobs
  look
  there "$what" || fail "There is no $what."
  there data || fail "Etcd of $id has no data now, and may need $what. First: $0 --undo $id"
  confirm "Delete:   $what, from $(at "$what"). Nothing can bring it back."
  state="$what may be deleted in part. Do not go back to it."
  shell_job "$id-etcd-remove" "data-$id-etcd-0" false <<SH
rm -rf "/data/$what"
echo "Deleted $what."
SH
  delete_jobs
  ;;
esac
