package kubevirt

import (
	"encoding/json"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// volumeSetupScript formats a volume that is blank and mounts it, once at first boot through cloud-init. It takes
// the disk, the mount point and 1 when the volume was made blank. Every check fails towards leaving the disk as
// it is: it formats only when blkid finds no signature at all (2 is its "nothing found") and the first MiB holds
// nothing but zeros, without -F, so mkfs refuses when it finds something itself. cloud-init's own fs_setup was not
// used: on a whole disk it formats with -F unless both label and type match what it was asked for, so a disk with
// another file system or a partition table would be lost.
// "Blank" in the user data is true only the first time it runs: a disk it has seen once is marked on the root disk
// before anything else, and never formatted again, even when it looks blank later (wiped by its user, or raw data
// past the first MiB) and cloud-init runs again for a new instance ID. A format cut short is not tried again either.
// The fstab entry has nofail, so a boot without the disk goes on. Nothing here stops the boot: it ends with 0.
const volumeSetupScript = `dev=$1 dir=$2 blank=$3
i=0
while [ ! -e "$dev" ] && [ "$i" -lt 30 ]; do sleep 1; i=$((i+1)); done
if [ ! -e "$dev" ]; then echo "fjord: $dev is not there; not mounted" >&2; exit 0; fi
seen=/var/lib/fjord/volumes/$(basename "$dev")
if [ "$blank" = 1 ] && [ ! -e "$seen" ]; then
  mkdir -p /var/lib/fjord/volumes && : > "$seen" || exit 0
  blkid -p "$dev" >/dev/null 2>&1; found=$?
  if [ "$found" = 2 ] && [ "$(head -c 1048576 "$dev" | tr -d '\000' | wc -c)" -eq 0 ]; then
    mkfs.ext4 -q "$dev" </dev/null || { echo "fjord: could not format $dev" >&2; exit 0; }
  fi
fi
type=$(blkid -p -o value -s TYPE "$dev" 2>/dev/null)
if [ -z "$type" ]; then echo "fjord: no file system on $dev; not mounted" >&2; exit 0; fi
mkdir -p "$dir" || exit 0
grep -q "^$dev " /etc/fstab 2>/dev/null || echo "$dev $dir $type defaults,nofail 0 2" >> /etc/fstab
mountpoint -q "$dir" || mount "$dir" || echo "fjord: could not mount $dir" >&2
exit 0
`

// VolumeMountPath is where a volume set up at first boot is mounted.
func VolumeMountPath(name string) string { return "/mnt/" + name }

// volumeSetupCommands are the runcmd entries that set up the VM's volumes, each a YAML flow list. The arguments
// reach the script as $1.. only; volume names are DNS labels and the device path is made from the volume ID.
func volumeSetupCommands(volumes []domain.Volume) []string {
	var commands []string
	for _, v := range volumes {
		blank := "1"
		if v.SourceSnapshotID != "" {
			blank = "0" // made from a snapshot: it holds data
		}
		args := []string{"sh", "-c", volumeSetupScript, "sh", VolumeDevicePath(v.ID), VolumeMountPath(v.Name), blank}
		quoted := make([]string, len(args))
		for i, arg := range args {
			q, _ := json.Marshal(arg)
			quoted[i] = string(q)
		}
		commands = append(commands, "["+strings.Join(quoted, ", ")+"]")
	}
	return commands
}
