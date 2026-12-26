package kubevirt

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// containerRuntime is docker or podman, whichever runs here; the script runs in a throwaway Linux container.
func containerRuntime(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"docker", "podman"} {
		if path, err := exec.LookPath(name); err == nil {
			if exec.Command(path, "info").Run() == nil {
				return path
			}
		}
	}
	if os.Getenv("CI") == "true" { // set by GitHub Actions, whose runners have docker: there the script must be tried
		t.Fatal("no docker or podman to run the volume setup script in Linux")
	}
	t.Skip("needs docker or podman to run the volume setup script in Linux")
	return ""
}

// runScript runs test, a bash script, in an ubuntu container with the volume setup script as /work/setup.sh.
// Disks stand in as files. mount and mountpoint are stubbed, as they need a privileged container: mount logs its
// arguments to /work/mounts. $NOW is a window that holds now, $OVER one that ended, $AHEAD one that starts later.
func runScript(t *testing.T, test string) string {
	t.Helper()
	runtime := containerRuntime(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "setup.sh"), []byte(volumeSetupScript), 0o644); err != nil {
		t.Fatal(err)
	}
	prelude := `set -e
mkdir -p /shim && printf '#!/bin/sh\necho "mount $*" >> /work/mounts\n' > /shim/mount && printf '#!/bin/sh\nexit 1\n' > /shim/mountpoint
chmod +x /shim/*; export PATH=/shim:$PATH
t=$(date +%s); NOW="$((t-60)) $((t+3600))"; OVER="$((t-7200)) $((t-3600))"; AHEAD="$((t+600)) $((t+4200))"
cd /work
`
	out, err := exec.Command(runtime, "run", "--rm", "-v", dir+":/work", "docker.io/library/ubuntu:24.04", "bash", "-c", prelude+test).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return string(out)
}

func expect(t *testing.T, got string, want, not []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q", w)
		}
	}
	for _, n := range not {
		if strings.Contains(got, n) {
			t.Errorf("unexpected %q", n)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// The script formats only a disk that is blank to the last byte of its first MiB and has no signature, and
// mounts only a file system.
func TestVolumeSetupScriptFormatsOnlyBlankDisks(t *testing.T) {
	got := runScript(t, `
for d in blank data parted junk other raid; do truncate -s 64M $d; done
mkfs.ext4 -q -L keep data </dev/null
mkfs.ext4 -q -L other other </dev/null; e2label other ""   # a file system with another label
# an MBR with one Linux partition at sector 2048, 65536 sectors long
printf '\000\000\000\000\203\000\000\000\000\010\000\000\000\000\001\000' | dd of=parted bs=1 seek=446 conv=notrunc 2>/dev/null
printf '\125\252' | dd of=parted bs=1 seek=510 conv=notrunc 2>/dev/null
printf 'not zero' | dd of=junk bs=1 seek=4096 conv=notrunc 2>/dev/null
mkswap -q raid    # a signature, as a RAID or LVM member has, but not a file system to mount
for d in blank data parted junk other raid; do blkid -p -o value -s UUID $d > $d.before 2>/dev/null || true; done
for d in blank data parted junk other raid; do sh setup.sh /work/$d /mnt/$d 1 $NOW 2>> log; done
sh setup.sh /work/missing /mnt/missing 1 $NOW 2>> log
for d in blank data parted junk other raid; do
  blkid -p -o value -s UUID $d > $d.after 2>/dev/null || true
  echo "$d type=$(blkid -p -o value -s TYPE $d || true) pt=$(blkid -p -o value -s PTTYPE $d || true) same=$(cmp -s $d.before $d.after && echo y || echo n)"
done
echo ---; grep -A1 '^# fjord volume' /etc/fstab || true; echo ---; cat mounts; echo ---; cat log`)
	expect(t, got, []string{
		"blank type=ext4 pt= same=n",                              // formatted
		"data type=ext4 pt= same=y", "other type=ext4 pt= same=y", // a file system is left as it was, and mounted
		"parted type= pt=dos same=y", "junk type= pt= same=y", "raid type=swap pt= same=y",
		"/work/blank /mnt/blank auto defaults,nofail 0 0", "/work/data /mnt/data auto defaults,nofail 0 0",
		"mount /work/blank /mnt/blank", "mount /work/data /mnt/data", "mount /work/other /mnt/other",
	}, []string{"blank type=ext4 pt= same=y", "junk type=ext4", "parted type=ext4", "/mnt/parted", "/mnt/junk", "/mnt/raid", "/mnt/missing"})
}

// "Blank" in the user data is true only the first time: a disk the script has seen once, a run outside the window
// (cloud-init cleaned or run for a new instance ID, a reverted root disk, another VM) and a clock behind the window
// format nothing, even a disk that looks blank: wiped by its user, or with raw data only past its first MiB.
func TestVolumeSetupScriptFormatsOnlyOnceAndInItsWindow(t *testing.T) {
	got := runScript(t, `
raw() { truncate -s 64M $1; printf 'raw data' | dd of=$1 bs=1M seek=8 conv=notrunc 2>/dev/null; }
raw seen; sh setup.sh /work/seen /mnt/seen 1 $NOW 2>/dev/null; echo "first run: $(blkid -p -o value -s TYPE seen || echo none)"
dd if=/dev/zero of=seen bs=1M count=2 conv=notrunc 2>/dev/null; printf 'raw data' | dd of=seen bs=1M seek=8 conv=notrunc 2>/dev/null
sh setup.sh /work/seen /mnt/seen 1 $NOW 2>/dev/null; echo "seen again: $(blkid -p -o value -s TYPE seen || echo none) raw=$(grep -c 'raw data' seen)"
raw over; sh setup.sh /work/over /mnt/over 1 $OVER 2>/dev/null; echo "over: $(blkid -p -o value -s TYPE over || echo none) raw=$(grep -c 'raw data' over)"
raw ahead; sh setup.sh /work/ahead /mnt/ahead 1 $AHEAD 2>/dev/null; echo "ahead: $(blkid -p -o value -s TYPE ahead || echo none) raw=$(grep -c 'raw data' ahead)"
raw snap; sh setup.sh /work/snap /mnt/snap 0 $NOW 2>/dev/null; echo "from a snapshot: $(blkid -p -o value -s TYPE snap || echo none) raw=$(grep -c 'raw data' snap)"`)
	// A new volume with raw data past its first MiB is formatted on its first run: the API made it blank, and the
	// script cannot tell such data from none. Every later run leaves it.
	expect(t, got, []string{"first run: ext4", "seen again: none raw=1", "over: none raw=1", "ahead: none raw=1", "from a snapshot: none raw=1"}, nil)
}

// A disk that cannot be read is not taken for a blank one.
func TestVolumeSetupScriptDoesNotFormatWhatItCannotRead(t *testing.T) {
	got := runScript(t, `
mkdir unreadable    # cmp and blkid fail on it, as on a disk with read errors
sh setup.sh /work/unreadable /mnt/unreadable 1 $NOW 2>> log
truncate -s 64M nocmp; mkdir -p /nocmp && ln -s "$(command -v blkid)" /nocmp/blkid
for c in sh date basename mkdir dirname mkfs.ext4 awk printf cat rm ls chattr sleep; do p=$(command -v $c) && ln -sf $p /nocmp/$c; done
PATH=/shim:/nocmp sh setup.sh /work/nocmp /mnt/nocmp 1 $NOW 2>> log
echo "nocmp: $(blkid -p -o value -s TYPE nocmp || echo none)"; cat log; cat mounts 2>/dev/null || true`)
	expect(t, got, []string{"nocmp: none", "unreadable is not blank", "nocmp is not blank"}, []string{"mount /work/unreadable", "mount /work/nocmp"})
}

// An image made from a VM brings its fstab: the old entry for the mount point is replaced by one for this disk,
// a user's own entry stays, and a second run adds nothing.
func TestVolumeSetupScriptKeepsOneEntryPerMountPoint(t *testing.T) {
	got := runScript(t, `
printf '# fjord volume\n/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_old /mnt/data auto defaults,nofail 0 0\nLABEL=mine /srv ext4 defaults 0 2\n' >> /etc/fstab
truncate -s 64M data
sh setup.sh /work/data /mnt/data 1 $NOW 2>/dev/null; sh setup.sh /work/data /mnt/data 1 $NOW 2>/dev/null
echo "ours=$(grep -c '^# fjord volume$' /etc/fstab) old=$(grep -c HARDDISK_old /etc/fstab) new=$(grep -c '^/work/data /mnt/data auto defaults,nofail 0 0$' /etc/fstab) mine=$(grep -c LABEL=mine /etc/fstab)"`)
	expect(t, got, []string{"ours=1 old=0 new=1 mine=1"}, nil)
}
