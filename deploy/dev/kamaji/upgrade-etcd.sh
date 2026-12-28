#!/usr/bin/env bash
# Gives the etcd and the backup job of user clusters the version in restore-cluster.yaml. See README.md.
#
#   upgrade-etcd.sh                      show which cluster has which
#   upgrade-etcd.sh <cluster ID>         upgrade one
#   upgrade-etcd.sh --all                upgrade one after the other, up to the first that fails
#   upgrade-etcd.sh --back <cluster ID>  go back to the one before
#
# Each cluster has a single etcd, so its API is down while that starts again. The script makes sure first that the nodes
# have the image and that a new backup is whole, and at the end that the cluster's API answers. It stops at the first thing
# that fails and says what to do. FJORD_KUBECTL is the kubectl command that reaches the cluster (default: kubectl).
set -euo pipefail

usage() {
  sed -n '4,7s/^# *//p' "$0" >&2
  exit 2
}
action=upgrade id=
case ${1:-} in
"") action=list ;;
--all) action=all; shift ;;
--back) action=back; shift; id=${1:-x}; shift || true ;;
*) id=$1; shift ;;
esac
[[ $# == 0 ]] && [[ -z $id || $id =~ ^k8s-[a-z0-9-]+$ ]] || usage

here=$(dirname "$0")
restore=$here/restore-cluster.sh
# shellcheck source=cluster-lib.sh
source "$here/cluster-lib.sh"
new=$(sed -n 's/^ *image: \(.*\/etcd:.*\)$/\1/p' "$here/restore-cluster.yaml")
before=fjord-cloud.io/etcd-image-before
checked=fjord-cloud.io/etcd-image-checked # set when a backup was made with it

annotation() { k get "sts/$1-etcd" -o "jsonpath={.metadata.annotations.${2//./\\.}}"; }
image_of() { k get "sts/$1-etcd" -o 'jsonpath={.spec.template.spec.containers[0].image}'; }

# version shows the "3.6.18" in the name of an image.
version() {
  [[ $1 =~ :v([0-9]+)\.([0-9]+)\.([0-9]+)(@|$) ]] || fail "The version of $1 is not known."
  echo "${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.${BASH_REMATCH[3]}"
}

clusters() {
  k get sts -l app.kubernetes.io/component=kubernetes-etcd \
    -o 'jsonpath={range .items[*]}{.metadata.labels.fjord-cloud\.io/kubernetes-cluster-id} {.spec.template.spec.containers[0].image}{"\n"}{end}'
}

# pull has every node on which the image may be needed fetch it, all at once. A StatefulSet ends the old pod before it knows
# whether the new one can start. The jobs have names of this run, as others may upgrade other clusters. It ends with 1 when
# it fails, and says why.
pull() { # image seconds
  local image=$1 list node run out n=0
  list=$(nodes) || return 1
  [[ -n $list ]] || { echo "There is no node that is Ready and takes pods." >&2; return 1; }
  run=fjord-etcd-pull-$(tr TZ tz <<<"$now")-$RANDOM
  for node in $list; do
    n=$((n + 1))
    echo "$node fetches $image"
    create >/dev/null <<YAML || return 1
apiVersion: batch/v1
kind: Job
metadata:
  name: $run-$n
  namespace: fjord-kubernetes
spec:
  backoffLimit: 0
  activeDeadlineSeconds: $2
  ttlSecondsAfterFinished: 600
  template:
    spec:
      nodeName: $node
      restartPolicy: Never
      automountServiceAccountToken: false
      containers:
        - name: pull
          image: $image
          command: ["etcd", "--version"]
          securityContext:
            runAsUser: 65534
            readOnlyRootFilesystem: true
YAML
  done
  n=0
  for node in $list; do
    n=$((n + 1))
    out=$(run_job "$run-$n") || { echo "$node did not fetch $image. $out" >&2; return 1; }
    [[ $out == *"etcd Version: $(version "$image")"* ]] || { echo "$node does not run etcd $(version "$image"): $out" >&2; return 1; }
    k delete job "$run-$n" --wait=false || true
  done
}

# nodes are those that are Ready and take pods or have an etcd. One that is dead must not stop the other clusters.
nodes() {
  local all used
  all=$(k get nodes -o 'jsonpath={range .items[*]}{.metadata.name} ready={.status.conditions[?(@.type=="Ready")].status} {.spec.unschedulable} {.spec.taints[*].effect}{"\n"}{end}') || return 1
  used=$(k get pods -l app.kubernetes.io/component=kubernetes-etcd -o 'jsonpath={range .items[*]}{.spec.nodeName}{"\n"}{end}') || return 1
  awk 'NR == FNR { used[$1]; next }
    / ready=True / && ($1 in used || (!/ true( |$)/ && !/NoSchedule|NoExecute/)) { print $1 }' <(echo "$used") <(echo "$all") | sort -u
}

# usable fails when etcd cannot be changed now: a restore is not finished, or its node is dead.
usable() {
  local active off count node ready
  active=$(running)
  [[ -z $active ]] || fail "The job $active of $id has not ended. See $restore."
  off=$(k get "cronjob/$id-etcd-backup" -o 'jsonpath={.spec.suspend}')
  count=$(k get "sts/$id-etcd" -o 'jsonpath={.spec.replicas}')
  [[ $off != true && $count != 0 ]] ||
    fail "Etcd of $id is stopped or its backups are off: a restore is not finished. First: $restore --finish $id, or $restore --undo $id"
  node=$(k get pod "$id-etcd-0" --ignore-not-found -o 'jsonpath={.spec.nodeName}')
  [[ -n $node ]] || return 0
  ready=$(k get node "$node" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}')
  [[ $ready == True ]] || fail "$node, where etcd of $id is, is not Ready, so etcd cannot be changed. Bring the node back first."
}

# settled fails while something else works on the cluster.
settled() {
  local active status want has
  usable
  active=$(k get "cronjob/$id-etcd-backup" -o 'jsonpath={.status.active[*].name}')
  [[ -z $active ]] || fail "A backup of $id runs now. Try again when it has ended."
  read -r status want has <<<"$(k get "tenantcontrolplane/$id" -o 'jsonpath={.status.kubernetesResources.version.status} v{.spec.kubernetes.version} v{.status.kubernetesResources.version.version}')"
  [[ $status == Ready && ${want#v} == "${has#v}" ]] || fail "The control plane of $id is not settled ($status, wants ${want#v}, has ${has#v}). Try again after its upgrade."
}

# answers waits until the cluster's API says that it is ready, its etcd included.
answers() {
  local said=
  for _ in $(seq "${POLLS:-60}"); do
    said=$(k get --raw "/api/v1/namespaces/fjord-kubernetes/services/https:$id:6443/proxy/readyz" 2>&1 || true)
    [[ $said != ok ]] || return 0
    sleep "${PAUSE:-5}"
  done
  fail "The API of $id is not ready: $said"
}

# change gives etcd another image and waits for it. A pod that cannot start would stay, so it is taken away.
change() { # image
  k set image "sts/$id-etcd" "etcd=$1"
  if [[ $action == back ]]; then
    k delete pod "$id-etcd-0" --ignore-not-found --timeout=2m
  fi
  k rollout status "sts/$id-etcd" --timeout=5m
  answers
  k set image "cronjob/$id-etcd-backup" "save=$1" "check=$1"
}

backup() { # name
  k delete job "$1" --ignore-not-found --cascade=foreground --timeout=2m
  k create job "--from=cronjob/$id-etcd-backup" "$1"
  run_job "$1"
  [[ $log == *"wrote /backup/etcd-"* ]] || fail "The backup $1 wrote no file."
  k delete job "$1" --wait=false
}

upgrade() {
  local old was jobs from to way_back=
  old=$(image_of "$id")
  was=$(annotation "$id" "$before")
  jobs=$(k get "cronjob/$id-etcd-backup" -o 'jsonpath={.spec.jobTemplate.spec.template.spec.initContainers[*].image}')
  if [[ $old == "$new" && $jobs == "$new $new" && (-z $was || $(annotation "$id" "$checked") == "$new") ]]; then
    echo "$id has $new already."
    return
  fi
  state="Nothing was changed in $id."
  # A run that was interrupted left the new image, and what was before it in the annotation.
  [[ $old == "$new" ]] || was=$old
  [[ -n $was ]] || was=$new
  from=$(version "$was") to=$(version "$new")
  [[ ${from%.*} == "${to%.*}" ]] || fail "From $from to $to there is no way back, as etcd may change its data. This script does not do that."
  ((${from##*.} <= ${to##*.})) || fail "$id has the newer $from. To go back to an older one: $0 --back $id"
  [[ $was == "$new" ]] || way_back="To go back to $from: $0 --back $id"
  take_lock
  settled
  answers
  echo "$id: a backup before the change"
  backup "$id-etcd-before-upgrade"
  settled # the backup took a while
  still_locked
  k annotate "sts/$id-etcd" "$before=$was" "$checked-" --overwrite
  state="Etcd of $id may be down. $way_back"
  change "$new"
  state="$id runs with etcd $to, but its backups may not work. $way_back"
  echo "$id: a backup after the change"
  backup "$id-etcd-after-upgrade"
  k annotate "sts/$id-etcd" "$checked=$new" --overwrite
  state="$id has etcd $to. $way_back"
  release
  echo "$id has etcd $to. $way_back"
}

confirm() { # what to type
  local answer=
  read -rp "Type $1 to go on: " answer || true
  [[ $answer == "$1" ]] || fail "That is not $1."
}

case $action in
list)
  echo "Upgrades go to $new"
  clusters
  ;;
upgrade)
  echo "$id has $(image_of "$id") and gets $new. Its API is down for a moment."
  confirm "$id"
  pull "$new" 600
  upgrade
  ;;
all)
  list=$(clusters)
  printf '%s\n' "$list" "All get $new, one after the other. The API of each is down for a moment."
  confirm all
  pull "$new" 600
  for id in $(awk 'NF == 2 { print $1 }' <<<"$list"); do
    upgrade
  done
  ;;
back)
  old=$(annotation "$id" "$before")
  [[ -n $old ]] || fail "$id was not upgraded."
  now_has=$(image_of "$id")
  from=$(version "$now_has") to=$(version "$old")
  [[ ${from%.*} == "${to%.*}" ]] || fail "The data of etcd $from cannot be used by $to."
  usable
  echo "$id has $now_has and goes back to $old, with the data of now. Its API is down for a moment."
  confirm "$id"
  # The node of etcd most likely has it still. What a node cannot fetch must not keep a cluster down.
  pull "$old" 120 || echo "It goes on without that." >&2
  take_lock
  usable
  still_locked
  k annotate "sts/$id-etcd" "$checked-"
  state="Etcd of $id may be down. To try again: $0 --back $id. To go to a backup instead: see $restore."
  change "$old"
  echo "$id has etcd $to again."
  ;;
esac
