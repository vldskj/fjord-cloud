package kubevirt

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// volumeSetupScript formats a volume that is blank and mounts it, at first boot through cloud-init. It takes the
// disk, the mount point, 1 when the API made the volume blank, and the window (Unix seconds) in which it may format.
// Every check fails towards leaving the disk as it is. It formats only when all of these hold:
//   - the API made the volume blank, the clock is inside the window (the user data says "blank" for good, so a run
//     after it, from cloud-init being cleaned, a new instance ID, a reverted root disk, or a clock that is behind,
//     formats nothing), and the disk was never seen before (a mark on the root disk, left before anything else);
//   - blkid finds no signature at all (2 is its "nothing found");
//   - the first MiB reads back as 1048576 zero bytes: a read error ends head early, so fewer are counted. head, tr
//     and wc are in every image; cmp is not (Rocky Linux 9's container image has none).
//
// mkfs runs without -F, so it refuses when it finds something itself. cloud-init's own fs_setup was not used: on a
// whole disk it formats with -F unless both label and type match what it was asked for.
// It mounts only a file system (not a RAID or LVM member), by the device itself, and keeps one fstab entry per
// mount point, its own, marked so that it removes only its own: an image made from a VM may bring an entry for a
// device that is gone. The new fstab is written to a copy beside it and moved over it, so a full root disk leaves
// the old one whole. The entry has nofail, so a boot without the disk goes on, and the empty mount point is made
// immutable, so that nothing is written to the root disk when the volume is not mounted. It always ends with 0.
const volumeSetupScript = `dev=$1 dir=$2 blank=$3 from=$4 until=$5
i=0
while [ ! -e "$dev" ] && [ "$i" -lt 30 ]; do sleep 1; i=$((i+1)); done
if [ ! -e "$dev" ]; then echo "fjord: $dev is not there; not mounted" >&2; exit 0; fi
seen=/var/lib/fjord/volumes/$(basename "$dev")
now=$(date +%s)
if [ "$blank" = 1 ] && [ ! -e "$seen" ] && [ "$now" -ge "$from" ] && [ "$now" -le "$until" ]; then
  mkdir -p /var/lib/fjord/volumes && : > "$seen" || exit 0
  blkid -p "$dev" >/dev/null 2>&1; found=$?
  zeros=$( { head -c 1048576 "$dev" || printf E; } | tr -dc '\000' | wc -c)
  if [ "$found" = 2 ] && [ "$zeros" -eq 1048576 ]; then
    mkfs.ext4 -q "$dev" </dev/null || { echo "fjord: could not format $dev" >&2; exit 0; }
  else
    echo "fjord: $dev is not blank; not formatted" >&2
  fi
fi
type=$(blkid -p -u filesystem -o value -s TYPE "$dev" 2>/dev/null)
if [ -z "$type" ]; then echo "fjord: no file system on $dev; not mounted" >&2; exit 0; fi
mkdir -p "$dir" || exit 0
new=/etc/fstab.fjord
if cp -p /etc/fstab "$new" 2>/dev/null && awk -v dir="$dir" -v dev="$dev" '
  held != "" { split($0, f, " "); held = ""; if (f[1] == dev || f[2] == dir) next; print "# fjord volume" }
  $0 == "# fjord volume" { held = $0; next }
  { print }
  END { if (held != "") print held }' /etc/fstab > "$new" &&
  printf '# fjord volume\n%s %s auto defaults,nofail 0 0\n' "$dev" "$dir" >> "$new" && sync && mv "$new" /etc/fstab; then
  :
else
  rm -f "$new"; echo "fjord: could not write /etc/fstab; $dir is not mounted at boot" >&2
fi
if ! mountpoint -q "$dir"; then
  [ -z "$(ls -A "$dir" 2>/dev/null)" ] && chattr +i "$dir" 2>/dev/null
  mount "$dev" "$dir" || echo "fjord: could not mount $dir" >&2
fi
exit 0
`

// volumeFormatWindow is how long after the user data is written the script may format a blank volume: long enough
// for a first boot, which waits for the root disk to be copied. A boot later than that leaves the volume blank, for
// its user to format. volumeClockSlack is how far behind the VM's clock may be at first boot.
const (
	volumeFormatWindow = time.Hour
	volumeClockSlack   = 10 * time.Minute
)

// VolumeMountPath is where a volume set up at first boot is mounted.
func VolumeMountPath(name string) string { return "/mnt/" + name }

// volumeSetupCommands are the runcmd entries that set up the VM's volumes, each a YAML flow list. The arguments
// reach the script as $1.. only; volume names are DNS labels and the device path is made from the volume ID.
func volumeSetupCommands(volumes []domain.Volume, now time.Time) []string {
	from, until := strconv.FormatInt(now.Add(-volumeClockSlack).Unix(), 10), strconv.FormatInt(now.Add(volumeFormatWindow).Unix(), 10)
	var commands []string
	for _, v := range volumes {
		blank := "1"
		if v.SourceSnapshotID != "" {
			blank = "0" // made from a snapshot: it holds data
		}
		args := []string{"sh", "-c", volumeSetupScript, "sh", VolumeDevicePath(v.ID), VolumeMountPath(v.Name), blank, from, until}
		quoted := make([]string, len(args))
		for i, arg := range args {
			q, _ := json.Marshal(arg)
			quoted[i] = string(q)
		}
		commands = append(commands, "["+strings.Join(quoted, ", ")+"]")
	}
	return commands
}
