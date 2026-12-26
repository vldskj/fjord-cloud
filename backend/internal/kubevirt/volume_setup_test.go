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
	t.Skip("needs docker or podman to run the volume setup script in Linux")
	return ""
}

// The script formats only a disk that is blank to the last byte of its first MiB and has no signature, and
// mounts whatever file system it finds. Disks stand in as files; mount is stubbed, as it needs a privileged
// container.
func TestVolumeSetupScriptFormatsOnlyBlankDisks(t *testing.T) {
	runtime := containerRuntime(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "setup.sh"), []byte(volumeSetupScript), 0o644); err != nil {
		t.Fatal(err)
	}
	test := `set -e
mkdir -p /shim && printf '#!/bin/sh\necho "mount $*" >> /work/mounts\n' > /shim/mount && printf '#!/bin/sh\nexit 1\n' > /shim/mountpoint
chmod +x /shim/*; export PATH=/shim:$PATH
cd /work
truncate -s 64M blank; truncate -s 64M data; truncate -s 64M parted; truncate -s 64M junk; truncate -s 64M xfsish
mkfs.ext4 -q -L keep data </dev/null
# an MBR with one Linux partition at sector 2048, 65536 sectors long
printf '\000\000\000\000\203\000\000\000\000\010\000\000\000\000\001\000' | dd of=parted bs=1 seek=446 conv=notrunc 2>/dev/null
printf '\125\252' | dd of=parted bs=1 seek=510 conv=notrunc 2>/dev/null
printf 'not zero' | dd of=junk bs=1 seek=4096 conv=notrunc 2>/dev/null
mkfs.ext4 -q -L other xfsish </dev/null; e2label xfsish ""   # a file system with another label
for d in blank data parted junk xfsish; do blkid -p -o value -s UUID $d > $d.uuid.before || true; done
for d in blank data parted junk xfsish; do sh setup.sh /work/$d /mnt/$d 1 2>> log || echo "exit $d $?" >> log; done
sh setup.sh /work/missing /mnt/missing 1 2>> log || echo "exit missing $?" >> log
for d in blank data parted junk xfsish; do echo "$d $(blkid -p -o value -s TYPE $d || true) $(blkid -p -o value -s PTTYPE $d || true) $(cmp -s $d.uuid.before <(blkid -p -o value -s UUID $d || true) 2>/dev/null; echo same=$?)"; done
echo ---; cat /etc/fstab | grep /work || true; echo ---; cat mounts || true; echo ---; cat log
`
	out, err := exec.Command(runtime, "run", "--rm", "-v", dir+":/work", "docker.io/library/ubuntu:24.04", "bash", "-c", test).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := string(out)
	t.Log(got)
	for _, want := range []string{
		"blank ext4", // formatted
		"data ext4  same=0", "xfsish ext4  same=0", // a file system is left as it was
		"parted  dos", // a partition table is left; nothing to mount
		"junk", // not blank: left
		"/work/blank /mnt/blank ext4 defaults,nofail 0 2",
		"/work/data /mnt/data ext4 defaults,nofail 0 2",
		"mount /mnt/blank", "mount /mnt/data",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, not := range []string{"junk ext4", "parted ext4", "/mnt/parted", "/mnt/junk", "/mnt/missing", "exit "} {
		if strings.Contains(got, not) {
			t.Errorf("unexpected %q", not)
		}
	}
}

// A second run, as after a reboot that ran cloud-init again, changes nothing.
func TestVolumeSetupScriptRunsTwiceSafely(t *testing.T) {
	runtime := containerRuntime(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "setup.sh"), []byte(volumeSetupScript), 0o644); err != nil {
		t.Fatal(err)
	}
	test := `set -e
mkdir -p /shim && printf '#!/bin/sh\nexit 0\n' > /shim/mount && printf '#!/bin/sh\nexit 1\n' > /shim/mountpoint
chmod +x /shim/*; export PATH=/shim:$PATH
cd /work && truncate -s 64M blank
sh setup.sh /work/blank /mnt/blank 1; a=$(blkid -p -o value -s UUID blank)
sh setup.sh /work/blank /mnt/blank 1; b=$(blkid -p -o value -s UUID blank)
[ "$a" = "$b" ] && echo same-fs
grep -c /mnt/blank /etc/fstab
`
	out, err := exec.Command(runtime, "run", "--rm", "-v", dir+":/work", "docker.io/library/ubuntu:24.04", "bash", "-c", test).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "same-fs\n1\n") {
		t.Fatalf("second run changed something:\n%s", out)
	}
}

// "Blank" in the user data is true only the first time. A disk the script has seen once is never formatted again,
// even when it looks blank later (wiped by its user, or raw data past the first MiB) and cloud-init runs again.
func TestVolumeSetupScriptFormatsADiskOnlyOnce(t *testing.T) {
	runtime := containerRuntime(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "setup.sh"), []byte(volumeSetupScript), 0o644); err != nil {
		t.Fatal(err)
	}
	test := `set -e
mkdir -p /shim && printf '#!/bin/sh\nexit 0\n' > /shim/mount && printf '#!/bin/sh\nexit 1\n' > /shim/mountpoint
chmod +x /shim/*; export PATH=/shim:$PATH
cd /work && truncate -s 64M disk
sh setup.sh /work/disk /mnt/disk 1
blkid -p -o value -s TYPE disk
dd if=/dev/zero of=disk bs=1M count=2 conv=notrunc 2>/dev/null    # its user wipes it, raw data may follow
printf 'raw data' | dd of=disk bs=1M seek=8 conv=notrunc 2>/dev/null
sh setup.sh /work/disk /mnt/disk 1
echo "after: $(blkid -p -o value -s TYPE disk || echo none)"
grep -c "raw data" disk
`
	out, err := exec.Command(runtime, "run", "--rm", "-v", dir+":/work", "docker.io/library/ubuntu:24.04", "bash", "-c", test).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := string(out); !strings.Contains(got, "after: none\n1\n") || !strings.HasPrefix(got, "ext4\n") {
		t.Fatalf("formatted again:\n%s", out)
	}
}
