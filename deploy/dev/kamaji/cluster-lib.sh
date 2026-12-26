# shellcheck shell=bash disable=SC2154,SC2034
# What restore-cluster.sh and upgrade-etcd.sh share; they source it. $id is the cluster, $action what the script does.

read -ra kubectl <<<"${FJORD_KUBECTL:-kubectl}"
k() { "${kubectl[@]}" -n fjord-kubernetes "$@" </dev/null; } # so that it does not take the answer to a question
create() { "${kubectl[@]}" -n fjord-kubernetes create -f -; }

now=$(date -u +%Y%m%dT%H%M%SZ)
state="Nothing was changed."
locked=
finally() {
  local code=$?
  [[ -z $locked ]] || k delete configmap "$locked" >/dev/null || true
  [[ $code == 0 ]] || printf "\nFAILED. %s\n" "$state" >&2
}
trap finally EXIT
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

# take_lock keeps a second run away from the cluster until this one ends. Fjord's API reads the lock too: meanwhile it does
# not upgrade or delete the cluster, nor change anything in its etcd.
take_lock() {
  local holder lock=$id-etcd-restore-lock
  if k create configmap "$lock" --from-literal="holder=$(id -un) on $(hostname), $action since $(at "x-$now")" \
    --from-literal="script=$(basename "$0")" >/dev/null; then
    locked=$lock
    return
  fi
  holder=$(k get configmap "$lock" --ignore-not-found -o 'jsonpath={.data.holder}' || true)
  [[ -n $holder ]] || fail "The lock of $id could not be made. See the error above."
  echo "Lock:     $holder" >&2
  fail "Another run works on $id. If it is surely gone: ${restore:-$0} --unlock $id"
}

# running says which of the jobs that move or delete data has not ended. "set -e" does not count inside $( ).
running() {
  local job found
  for job in "$id"-etcd-{restore,undo,remove}; do
    found=$(k get job "$job" --ignore-not-found -o 'jsonpath={.metadata.name} {.status.conditions[*].type}') || return 1
    [[ -z ${found// /} || " $found " == *" Complete "* || " $found " == *" Failed "* ]] || echo "$job"
  done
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
