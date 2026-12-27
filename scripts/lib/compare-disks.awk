# Tells where the database and the cluster do not have the same disk for a volume or a VM.
# Input, as separate files: "<volume|vm> <id> <generation>" from the database, a disk name per line from the cluster,
# and "<vm> <disk name>..." of what each VM uses.
FILENAME == ARGV[1] {
  base = $2 ($1 == "volume" ? "-volume" : "-rootdisk")
  what[base] = $1 " " $2
  wanted[base] = ($3 == 0 ? base : base "-r" $3)
  order[++n] = base
  next
}
FILENAME == ARGV[2] {
  base = $1
  sub(/-r[1-9][0-9]*$/, "", base)
  if (!($1 in seen)) { seen[$1] = 1; has[base] = has[base] " " $1 }
  next
}
{ for (i = 2; i <= NF; i++) user[$i] = $1 }
END {
  for (i = 1; i <= n; i++) {
    base = order[i]
    if (has[base] == " " wanted[base]) continue
    different++
    printf "%s: the database has %s; the cluster has%s", what[base], wanted[base], (has[base] == "" ? " none" : "")
    count = split(has[base], names, " ")
    for (j = 1; j <= count; j++) printf " %s%s", names[j], ((names[j] in user) ? " (used by VM " user[names[j]] ")" : "")
    print ""
  }
  if (different) print different " of " n " differ"
  else print "all " (n + 0) " volumes and VMs have the disk that the database says"
}
