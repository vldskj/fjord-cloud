# Runs HAProxy, follows the mounted config, and prints every target's state every 5 seconds as
# "KLB <port>/<target id> <state>". A config HAProxy refuses is tried once and the running one kept. A stop comes as USR1,
# the HAProxy image's stop signal, or as TERM.
# "KLB config applied" or "KLB config stale" says with them whether HAProxy runs the mounted config.
#
# A target that only goes on, off or to another address is changed in the running HAProxy, which leaves all connections alone.
# Anything else takes a reload, and so does a change that did not work out: what counts is what HAProxy says it runs.
#
# Old processes keep their connections after a reload, unless more than 200 MB is in use: then they are closed, as
# 200 MB, 15 MB for the new process and an estimated 275 MB for 2000 stalled uploads just fit in 512 MB. This does
# not cover 2000 new connections stalled both ways, nor kept connections that stall later. Not knowing the use
# counts as too much.

query() { echo "$1" | nc -w 2 127.0.0.1 9999; }

# The targets that are on in the config $1, as "<listener>/<target id> <address>:<port>".
wanted() { awk '/^listen / { l = $2 } /^  server / && $NF != "disabled" { print l "/" $2, $3 }' "$1" | sort; }

# The rows of "show servers state" for the targets that are on, or with -v names=1 as wanted prints them. Column 7 has flags:
# 1, 2 and 32 for off. 4 only says that the target was off in the config HAProxy started with.
is_on='$1 ~ /^[0-9]+$/ && NF > 18 && $7 % 4 == 0 && int($7 / 32) % 2 == 0'
running() {
  query "show servers state" > /tmp/state
  grep -q '^# be_id' /tmp/state && awk "$is_on"' { print $2 "/" $4, $5 ":" $19 }' /tmp/state | sort
}

# The config $1 without what can be changed in the running HAProxy.
fixed() { awk '/^listen / { l = $2 } /^  server / { $3 = ""; sub(/ disabled$/, ""); print "server", l, $0; next } { print }' "$1"; }

# Whether HAProxy, when it was started with the config whose fixed part is $2, can take the config $1 without a reload. It may
# have targets the config has no more: those are off.
can_follow() {
  fixed "$1" | awk '
    FILENAME != "-" { if (/^server /) known[$0] = 1; else line[n++] = $0; next }
    /^server /      { if (!($0 in known)) other = 1; next }
                    { if (line[m++] != $0) other = 1 }
    END             { exit other || m != n }' "$2" -
}

# The targets in the file $2, as wanted and running print them, under the listener that runs on the same port, and with the
# target port of that one. Those of a port that only one of the config $1 and the one that runs has are left out.
shared() {
  awk '
    FNR == 1             { file++ }
    file < 3 && /^listen / { split($2, l, "-"); if (file == 1) has[l[1]] = 1; else runs[l[1]] = $2 }
    file < 3             { next }
                         { split($1, name, "/"); split(name[1], l, "-"); split($2, at, ":") }
    l[1] in has && l[1] in runs { split(runs[l[1]], r, "-"); print runs[l[1]] "/" name[2], at[1] ":" r[2] }' "$1" /tmp/fixed "$2" | sort
}

# Brings the running targets to those of the config $1. It fails when they are not the same afterwards. When that config does
# not run, $2 is "shared": a listener whose target port changes has another name in it, and its targets go on and off under the
# name that runs. What only one of the two configs has on a port stays as it is.
follow() {
  wanted "$1" > /tmp/wanted
  running > /tmp/running || return 1
  if [ "$2" = shared ]; then
    for list in wanted running; do
      shared "$1" /tmp/$list > /tmp/$list.shared
      mv /tmp/$list.shared /tmp/$list
    done
  fi
  cmp -s /tmp/wanted /tmp/running && return 0
  awk 'FILENAME == ARGV[1] { on[$1] = $2; next } !($1 in on) { print $1, "off" }' /tmp/wanted /tmp/running > /tmp/changes
  awk 'FILENAME == ARGV[1] { on[$0] = 1; next } !($0 in on)' /tmp/running /tmp/wanted >> /tmp/changes
  while read -r target address; do
    # Only what the API makes: nothing that could end a command and begin another.
    case $target$address in *[!a-z0-9/.:-]*) return 1 ;; esac
    if [ "$address" = off ]; then
      query "set server $target state maint" > /dev/null
    else
      query "set server $target state maint; set server $target addr ${address%:*} port ${address##*:}; set server $target state ready" > /dev/null
    fi
  done < /tmp/changes
  running > /tmp/running || return 1
  [ "$2" != shared ] || { shared "$1" /tmp/running > /tmp/running.shared; mv /tmp/running.shared /tmp/running; }
  cmp -s /tmp/wanted /tmp/running
}

# Every config HAProxy is given has a number, which it tells once it runs it. /tmp/fixed is of the config it runs: one that it
# could not start with, though it was valid, leaves it as it was.
reads=1 taken=1
see_what_runs() {
  told=$(query "get var proc.fjord_read" | sed -n 's/.*value=<\([0-9]*\)>.*/\1/p')
  if [ "$told" = $reads ] && [ $taken != $reads ]; then
    mv /tmp/fixed.new /tmp/fixed
    taken=$reads
  fi
  [ $taken = $reads ]
}
numbered() { sed "s/^global\$/&\n  set-var proc.fjord_read int($reads)/" "$1"; }

# Has HAProxy read the config $1. The new process gets the states of the targets that stay as they are. A saved state would win
# over the config: a target that was off would stay off, and one that is off now would come on. It fails when the config does
# not run a few seconds later.
reload() {
  query "show servers state" > /tmp/state
  wanted "$1" > /tmp/wanted
  awk "FILENAME == ARGV[1] { on[\$0] = 1; next } !/^[0-9]+ / || ($is_on && ((\$2 \"/\" \$4 \" \" \$5 \":\" \$19) in on))" /tmp/wanted /tmp/state > /tmp/server-state.new
  mv /tmp/server-state.new /tmp/server-state
  reads=$((reads + 1))
  numbered "$1" > /tmp/live.new
  used=$(cat /sys/fs/cgroup/memory.current)
  if [ "${used:-999999999}" -gt 209715200 ]; then
    sed -i 's/^  mworker-max-reloads .*/  mworker-max-reloads 0/' /tmp/live.new
    echo "memory in use: ${used:-unknown}, closing the connections of old processes"
  fi
  mv /tmp/live.new /tmp/live.cfg
  fixed "$1" > /tmp/fixed.new
  kill -USR2 $pid
  echo "reload requested"
  for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
    see_what_runs && return 0
    sleep 0.25
  done
  echo "reload failed, the config before goes on"
  return 1
}

cp /cfg/haproxy.cfg /tmp/seen.cfg
cp /tmp/seen.cfg /tmp/good.cfg
numbered /tmp/seen.cfg > /tmp/live.cfg
fixed /tmp/seen.cfg > /tmp/fixed
: > /tmp/server-state
haproxy -W -db -f /tmp/live.cfg & pid=$!
trap 'kill -TERM $pid; wait $pid; exit 0' TERM USR1
# A failed reload is tried three times more, after 1, 5 and 25 minutes. Each one refuses new connections for a second or two,
# and counts for mworker-max-reloads: the fourth is the last that keeps the open connections when it works.
first_wait=${FJORD_RETRY_SECONDS:-60}
state=applied refused=
tick=0 wrong=0 tries=0 wait=$first_wait next=0
while kill -0 $pid 2>/dev/null; do
  if ! cmp -s /cfg/haproxy.cfg /tmp/seen.cfg; then
    cp /cfg/haproxy.cfg /tmp/seen.cfg
    if haproxy -c -q -f /tmp/seen.cfg; then
      refused=
      cp /tmp/seen.cfg /tmp/good.cfg
      see_what_runs
      if [ $taken != $reads ] && ! can_follow /tmp/good.cfg /tmp/fixed && can_follow /tmp/good.cfg /tmp/fixed.new; then
        # Only targets differ from the config that failed last: that is no reason to try it sooner, or more often.
        follow /tmp/good.cfg shared && echo "targets changed"
      else
        # A reload that failed may still work late, so what runs is looked at again from the next round on.
        wrong=0 tries=0 wait=$first_wait next=0
        if can_follow /tmp/good.cfg /tmp/fixed && follow /tmp/good.cfg; then
          echo "targets changed"
        else
          reload /tmp/good.cfg
          next=$((tick + wait))
        fi
      fi
    else
      refused=1
      echo "config refused, keeping the last one"
    fi
  fi
  if [ $((tick % 5)) = 0 ]; then
    query "show stat -1 4 -1" | awk -F, '/^l[0-9]/ { split(substr($1, 2), port, "-"); print "KLB " port[1] "/" $2 " " ($37 ~ /INI/ ? "INI" : $18) }'
    if [ $tick -gt 0 ]; then
      see_what_runs
      if ! can_follow /tmp/good.cfg /tmp/fixed; then
        # What runs is another config than the last one. The targets of what both have can still go on and off.
        state=stale
        follow /tmp/good.cfg shared
        if [ $tries -lt 3 ] && [ $tick -ge $next ]; then
          tries=$((tries + 1)) wait=$((wait * 5))
          next=$((tick + wait))
          if reload /tmp/good.cfg; then
            state=applied
          elif [ $tries = 3 ]; then
            echo "the last config does not run, and is not tried again"
          fi
        fi
      # A change may have gone to a process that was just being replaced. What keeps going wrong gets one reload for a config.
      elif follow /tmp/good.cfg; then
        [ $wrong -ge 2 ] || wrong=0
        state=applied
      else
        wrong=$((wrong + 1))
        [ $wrong != 2 ] || { echo "targets are not as configured"; reload /tmp/good.cfg; }
        [ $wrong != 4 ] || echo "targets are not as configured after a reload either"
        [ $wrong -lt 4 ] || state=stale
      fi
      if [ $refused ]; then echo "KLB config stale"; else echo "KLB config $state"; fi
    fi
  fi
  tick=$((tick + 1))
  sleep 1
done
exit 1
