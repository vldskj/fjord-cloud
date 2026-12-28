//go:build e2e

package e2e

import (
	"strings"
	"time"
)

// value runs cmd in the guest and returns its exit status and only what it printed. The console also echoes the
// command line, wrapped at 80 columns; the split quotes keep the markers out of that echo.
func (c *console) value(cmd string, timeout time.Duration) (int, string) {
	c.t.Helper()
	rc, out := c.run(`v=$(`+cmd+`); r=$?; echo "<""<$v>"">"; (exit $r)`, timeout)
	i, j := strings.Index(out, "<<"), strings.LastIndex(out, ">>")
	if i < 0 || j < i {
		c.t.Fatalf("no output of %q: %q", cmd, out)
	}
	return rc, strings.TrimSpace(out[i+2 : j])
}

// guestDisk names the guest's disk of a volume, /dev/sdX, by the serial that ends its devicePath
// (/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_<serial>), read from each SCSI disk's VPD page 0x80: CirrOS has no udev
// links. It waits for the disk to show up, and stops the test when more than one disk has the serial, so that nothing
// is written to another disk.
func (c *console) guestDisk(devicePath string) string {
	c.t.Helper()
	const prefix = "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_"
	serial := strings.TrimPrefix(devicePath, prefix)
	if serial == devicePath || serial == "" || strings.Trim(serial, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		c.t.Fatalf("not a volume's device path: %q", devicePath)
	}
	var names []string
	for start := time.Now(); time.Since(start) < 2*time.Minute; time.Sleep(5 * time.Second) {
		_, out := c.value("for d in /sys/block/sd*; do grep -qs "+serial+" $d/device/vpd_pg80 && echo /dev/${d##*/}; done", 30*time.Second)
		names = strings.Fields(out)
		if len(names) > 1 {
			c.t.Fatalf("disks with serial %s: %v", serial, names)
		}
		if len(names) == 1 {
			return names[0]
		}
	}
	c.t.Fatalf("no disk with serial %s", serial)
	return ""
}

// fileOn reads a file from a partition of a guest disk, mounted read-only for it and let go after: looking for a mark
// across a whole disk takes longer than a command may.
func (c *console) fileOn(partition, file string) (int, string) {
	c.t.Helper()
	// mount's own complaint, when it has one, is what the caller is shown.
	return c.value("sudo mount -o ro "+partition+" /mnt 2>&1 && { sudo cat /mnt"+file+"; r=$?; sudo umount /mnt; (exit $r); }", time.Minute)
}
