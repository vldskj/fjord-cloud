//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

const (
	backupProject = "data"
	// diskNamespace holds the volumes' disks and the backup store's claim, where the mover's Jobs run.
	diskNamespace = "fjord-vms"
	// diskUID is the owner of the volumes' disk files and of the mover.
	diskUID = 107
	// shellImage has sh, dd, sha256sum and du; it is used in other e2e tests already.
	shellImage = "docker.io/library/postgres:16-alpine"
)

type backupView struct {
	ID, Status, StatusMessage string
	StoredBytes               int64
}

type volumeView struct {
	ID, Status, StatusMessage, RestoreState, RestoreError string
}

// TestVolumeBackups backs up a 1 GiB volume with tens of MiB of data on it, and makes volumes from the backup:
//   - the volume made holds the same bytes, and stays sparse;
//   - the store holds the backup's files, owned by the mover, and nothing after the backup is deleted;
//   - a restore onto a disk that holds data is refused, and its bytes are unchanged;
//   - a cancelled restore leaves no failed volume: it is gone, or held when its copy had not found the disk blank;
//   - its record alone is not deleted while the store can be read (409 BACKUP_STORE_READABLE);
//   - where disks grow, the volume grown to 2 GiB is backed up at 2 GiB and a volume made from that is 2 GiB with the
//     same bytes as the grown source; the size of the disk files is only logged.
//
// The mover reaching the store at all shows the NetworkPolicy lets it reach the NFS server.
func TestVolumeBackups(t *testing.T) {
	e := newEnv(t)
	var health struct{ Backups bool }
	e.mustCall(t, http.MethodGet, "/health", nil, http.StatusOK, &health)
	if !health.Backups {
		t.Skip("this cloud has no backup store")
	}
	core := newLBCluster(t, e).core
	n := time.Now().Unix() % 100000
	base := "/projects/" + backupProject
	storeClaim := os.Getenv("FJORD_E2E_BACKUP_PVC")
	if storeClaim == "" {
		storeClaim = "fjord-backups"
	}

	// A volume with 32 MiB of random bytes at its start and 16 MiB at 600 MiB; the rest is never written.
	src := e.createVolume(t, fmt.Sprintf("e2e-bk-%d", n))
	srcSum := runDiskPod(t, core, fmt.Sprintf("e2e-bk-write-%d", n), map[string]string{"/d": claimOf(src)}, false,
		"dd if=/dev/urandom of=/d/disk.img bs=1M count=32 conv=notrunc 2>/dev/null && "+
			"dd if=/dev/urandom of=/d/disk.img bs=1M count=16 seek=600 conv=notrunc 2>/dev/null && sync && "+
			"sha256sum /d/disk.img | cut -d' ' -f1")
	t.Logf("source disk %s", srcSum)

	b := e.createBackup(t, fmt.Sprintf("e2e-bk-%d", n), src)
	ready := e.waitBackup(t, b, "Ready")
	if ready.StoredBytes < 48<<20 || ready.StoredBytes > 100<<20 {
		t.Errorf("stored %d bytes for 48 MiB of random data", ready.StoredBytes)
	}

	// Its record alone is not deleted while the store can be read: deleted from its project, its files go too.
	var refused struct {
		Error struct{ Code string }
	}
	if code, err := e.request(http.MethodDelete, "/admin/backup-records/"+backupProject+"/"+b, nil, &refused); err != nil ||
		code != http.StatusConflict || refused.Error.Code != "BACKUP_STORE_READABLE" {
		t.Errorf("forget a backup on a store that can be read: %d %s %v, want 409 BACKUP_STORE_READABLE", code, refused.Error.Code, err)
	}

	// The store holds the backup's files, written by the mover, under the project and the backup's IDs.
	listing := runDiskPod(t, core, fmt.Sprintf("e2e-bk-store-%d", n), map[string]string{"/s": storeClaim}, true,
		"cat /s/.fjord-store/id >/dev/null && ls -ln /s/"+backupProject+"/"+b+" | tail -n +2 | awk '{print $1, $3, $9}'")
	t.Logf("store: %s", strings.ReplaceAll(listing, "\n", " | "))
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != strconv.Itoa(diskUID) || f[0][8] == 'w' {
			t.Errorf("a file of the backup is not the mover's, or anybody may write it: %q", line)
		}
	}
	if !strings.Contains(listing, "backup.json") || !strings.Contains(listing, "disk-0.img.gz") {
		t.Errorf("the backup's files are not there: %q", listing)
	}

	// A volume made from it holds the same bytes, and only the written parts take room.
	restored := e.restoreFrom(t, b, fmt.Sprintf("e2e-bk-r-%d", n))
	e.waitRestored(t, restored, "")
	out := runDiskPod(t, core, fmt.Sprintf("e2e-bk-read-%d", n), map[string]string{"/d": claimOf(restored)}, true,
		"sha256sum /d/disk.img | cut -d' ' -f1; du -k /d/disk.img | cut -f1")
	sum, kib, _ := strings.Cut(out, "\n")
	if sum != srcSum {
		t.Errorf("the restored disk is %s, the source %s", sum, srcSum)
	}
	if k, _ := strconv.Atoi(strings.TrimSpace(kib)); k > 200<<10 {
		t.Errorf("the restored disk takes %d KiB for 48 MiB of data: not sparse", k)
	}

	// A restore onto a disk that holds data writes nothing. The restore is asked for while a backup has the line, and
	// the data is put on its blank disk before its turn. Restores go before backups, so a backup that is already
	// running is what keeps it waiting; when the backup ends first, this part cannot be seen and is skipped.
	busy := e.createBackup(t, fmt.Sprintf("e2e-bk-busy-%d", n), src)
	eventually(t, 10*time.Minute, "the second backup to start", func() (bool, string) {
		var got struct{ Data backupView }
		e.mustCall(t, http.MethodGet, base+"/backups/"+busy, nil, http.StatusOK, &got)
		return got.Data.Status == "Running", got.Data.Status
	})
	dirty := e.restoreFrom(t, b, fmt.Sprintf("e2e-bk-dirty-%d", n))
	waitClaimBound(t, core, claimOf(dirty))
	dirtySum := runDiskPod(t, core, fmt.Sprintf("e2e-bk-dirt-%d", n), map[string]string{"/d": claimOf(dirty)}, false,
		"printf 'not the backup' | dd of=/d/disk.img bs=1 seek=4096 conv=notrunc 2>/dev/null && sync && sha256sum /d/disk.img | cut -d' ' -f1")
	if v := e.volume(t, dirty); v.RestoreState != "Queued" {
		t.Logf("the restore's turn came before its disk was written to (%s): a restore onto data is not seen this run", v.RestoreState)
	} else {
		held := e.waitRestored(t, dirty, "Held")
		if !strings.Contains(held.RestoreError, "already holds data") {
			t.Errorf("held for %q", held.RestoreError)
		}
		after := runDiskPod(t, core, fmt.Sprintf("e2e-bk-dirt-read-%d", n), map[string]string{"/d": claimOf(dirty)}, true,
			"sha256sum /d/disk.img | cut -d' ' -f1")
		if after != dirtySum {
			t.Errorf("the disk that held data changed: %s, then %s", dirtySum, after)
		}
	}
	e.waitBackup(t, busy, "Ready")

	// A cancelled restore leaves no failed volume.
	cancelled := e.restoreFrom(t, b, fmt.Sprintf("e2e-bk-c-%d", n))
	eventually(t, 10*time.Minute, "the restore to start", func() (bool, string) {
		v := e.volume(t, cancelled)
		return v.RestoreState == "Running", v.RestoreState
	})
	time.Sleep(20 * time.Second)
	e.mustCall(t, http.MethodPost, base+"/volumes/"+cancelled+"/restore/cancel", nil, http.StatusAccepted, nil)
	eventually(t, 10*time.Minute, "the cancelled restore to end", func() (bool, string) {
		var v struct{ Data volumeView }
		code, err := e.request(http.MethodGet, base+"/volumes/"+cancelled, nil, &v)
		if err != nil {
			return false, err.Error()
		}
		if code == http.StatusNotFound {
			t.Log("the cancelled restore's volume went")
			return true, ""
		}
		if v.Data.RestoreState == "Failed" {
			t.Errorf("a cancelled restore failed: %s", v.Data.RestoreError)
			return true, ""
		}
		if v.Data.RestoreState == "Held" {
			t.Logf("the cancelled restore's volume is held: %s", v.Data.RestoreError)
			return true, ""
		}
		return false, v.Data.RestoreState
	})

	e.grownVolumeBackup(t, core, src, srcSum, n)

	// A volume whose restore is held still needs its backup, so the backup stays until that volume is deleted.
	if e.volume(t, dirty).RestoreState == "Held" {
		e.mustCall(t, http.MethodDelete, base+"/backups/"+b, nil, http.StatusConflict, nil)
	}
	e.deleteUntilGone(t, base+"/volumes/"+dirty)

	// Deleted, a backup's files go.
	for _, id := range []string{busy, b} {
		e.mustCall(t, http.MethodDelete, base+"/backups/"+id, nil, http.StatusAccepted, nil)
	}
	eventually(t, 10*time.Minute, "the backups to go", func() (bool, string) {
		gone := 0
		for _, id := range []string{busy, b} {
			if code, _ := e.request(http.MethodGet, base+"/backups/"+id, nil, nil); code == http.StatusNotFound {
				gone++
			}
		}
		return gone == 2, fmt.Sprintf("%d of 2 gone", gone)
	})
	left := runDiskPod(t, core, fmt.Sprintf("e2e-bk-gone-%d", n), map[string]string{"/s": storeClaim}, true,
		"ls -A /s/"+backupProject+"/"+b+" 2>/dev/null | wc -l")
	if strings.TrimSpace(left) != "0" {
		t.Errorf("%s files left of a deleted backup", left)
	}
}

func claimOf(volumeID string) string { return kubevirt.VolumeClaimName(volumeID, 0) }

// createVolume makes a 1 GiB volume, waits until it is available, and deletes it at the end.
func (e *env) createVolume(t *testing.T, name string) string {
	t.Helper()
	var v struct{ Data volumeView }
	e.mustCall(t, http.MethodPost, "/projects/"+backupProject+"/volumes", map[string]any{"name": name, "sizeGiB": 1}, http.StatusCreated, &v)
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+backupProject+"/volumes/"+v.Data.ID) })
	eventually(t, 10*time.Minute, "volume "+name+" to be available", func() (bool, string) {
		got := e.volume(t, v.Data.ID)
		return got.Status == "Available", got.Status
	})
	return v.Data.ID
}

func (e *env) volume(t *testing.T, id string) volumeView {
	t.Helper()
	var v struct{ Data volumeView }
	e.mustCall(t, http.MethodGet, "/projects/"+backupProject+"/volumes/"+id, nil, http.StatusOK, &v)
	return v.Data
}

// createBackup asks for a backup of a volume, and deletes it at the end.
func (e *env) createBackup(t *testing.T, name, volumeID string) string {
	t.Helper()
	var b struct{ Data backupView }
	e.mustCall(t, http.MethodPost, "/projects/"+backupProject+"/backups", map[string]any{"name": name, "volumeId": volumeID}, http.StatusCreated, &b)
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+backupProject+"/backups/"+b.Data.ID) })
	return b.Data.ID
}

func (e *env) waitBackup(t *testing.T, id, status string) backupView {
	t.Helper()
	var b struct{ Data backupView }
	eventually(t, 15*time.Minute, "backup "+id+" to be "+status, func() (bool, string) {
		e.mustCall(t, http.MethodGet, "/projects/"+backupProject+"/backups/"+id, nil, http.StatusOK, &b)
		if b.Data.Status == "Failed" && status != "Failed" {
			t.Fatalf("backup %s failed: %s", id, b.Data.StatusMessage)
		}
		return b.Data.Status == status, b.Data.Status
	})
	return b.Data
}

// restoreFrom makes a volume from a backup, and deletes it at the end.
func (e *env) restoreFrom(t *testing.T, backupID, name string) string {
	t.Helper()
	var v struct{ Data volumeView }
	e.mustCall(t, http.MethodPost, "/projects/"+backupProject+"/backups/"+backupID+"/volumes", map[string]any{"name": name}, http.StatusCreated, &v)
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+backupProject+"/volumes/"+v.Data.ID) })
	return v.Data.ID
}

// waitRestored waits for a restore to end as state says: "" when it filled the volume.
func (e *env) waitRestored(t *testing.T, id, state string) volumeView {
	t.Helper()
	var v volumeView
	eventually(t, 15*time.Minute, "volume "+id+" to be restored as "+strconv.Quote(state), func() (bool, string) {
		v = e.volume(t, id)
		if v.RestoreState != state && (v.RestoreState == "Failed" || v.RestoreState == "Held") {
			t.Fatalf("volume %s ended %s: %s", id, v.RestoreState, v.RestoreError)
		}
		return v.RestoreState == state && (state != "" || v.Status == "Available"), v.RestoreState + " " + v.Status
	})
	return v
}

func waitClaimBound(t *testing.T, core kubernetes.Interface, claim string) {
	t.Helper()
	eventually(t, 10*time.Minute, "claim "+claim+" to be bound", func() (bool, string) {
		pvc, err := core.CoreV1().PersistentVolumeClaims(diskNamespace).Get(context.Background(), claim, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		return pvc.Status.Phase == corev1.ClaimBound, string(pvc.Status.Phase)
	})
}

// runDiskPod runs script in a pod of its own as the disks' owner, with claims mounted at their paths, and returns what
// it printed. The pod is deleted, and gone, before it returns: a volume's disk is then free again.
func runDiskPod(t *testing.T, core kubernetes.Interface, name string, claims map[string]string, readOnly bool, script string) string {
	t.Helper()
	ctx := context.Background()
	uid, no, yes := int64(diskUID), false, true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app.kubernetes.io/name": "fjord-e2e"}},
		Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: &no,
			SecurityContext: &corev1.PodSecurityContext{RunAsUser: &uid, RunAsGroup: &uid, RunAsNonRoot: &yes,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{Name: "sh", Image: shellImage,
				Command:                  []string{"sh", "-c", "set -o pipefail; (" + script + ") > /dev/termination-log"},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}}}}
	i := 0
	for path, claim := range claims {
		v := fmt.Sprintf("v%d", i)
		i++
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: v, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: readOnly}}})
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: v, MountPath: path, ReadOnly: readOnly})
	}
	pods := core.CoreV1().Pods(diskNamespace)
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	remove := func() {
		_ = pods.Delete(ctx, name, metav1.DeleteOptions{})
		retry(t, "pod "+name+" to go", func() (bool, string) {
			_, err := pods.Get(ctx, name, metav1.GetOptions{})
			return err != nil, "still there"
		})
	}
	t.Cleanup(remove)
	var out string
	eventually(t, 10*time.Minute, "pod "+name+" to end", func() (bool, string) {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		for _, s := range p.Status.ContainerStatuses {
			if s.State.Terminated != nil {
				out = strings.TrimSpace(s.State.Terminated.Message)
				if s.State.Terminated.ExitCode != 0 {
					t.Fatalf("pod %s failed: %s", name, out)
				}
				return true, ""
			}
		}
		return false, string(p.Status.Phase)
	})
	remove()
	return out
}

// grownVolumeBackup grows src from 1 to 2 GiB, where disks grow, backs it up and makes a volume from that backup. The
// backup records the size asked for; the volume made has it, and the same bytes as src.
func (e *env) grownVolumeBackup(t *testing.T, core kubernetes.Interface, src, srcSum string, n int64) {
	t.Helper()
	var health struct {
		VolumeGrowth bool `json:"volumeGrowth"`
	}
	e.mustCall(t, http.MethodGet, "/health", nil, http.StatusOK, &health)
	if !health.VolumeGrowth {
		t.Log("disks do not grow here: no backup of a grown volume")
		return
	}
	base := "/projects/" + backupProject
	type grownView struct {
		SizeBytes int64
		Growing   bool
		Status    string
	}
	read := func(id string) grownView {
		var v struct{ Data grownView }
		e.mustCall(t, http.MethodGet, base+"/volumes/"+id, nil, http.StatusOK, &v)
		return v.Data
	}
	e.mustCall(t, http.MethodPost, base+"/volumes/"+src+"/grow", map[string]any{"sizeGiB": 2}, http.StatusAccepted, nil)
	eventually(t, 3*time.Minute, "the volume to grow", func() (bool, string) {
		v := read(src)
		return !v.Growing, v.Status
	})
	// What the source holds once grown: the same bytes in a disk file of the size it had, unless something grew the
	// file too, which is only logged. The volume made from the backup must hold what the source holds then.
	grown := runDiskPod(t, core, fmt.Sprintf("e2e-bk-gsrc-%d", n), map[string]string{"/d": claimOf(src)}, true,
		"sha256sum /d/disk.img | cut -d' ' -f1; stat -c %s /d/disk.img")
	grownSum, grownSize, _ := strings.Cut(grown, "\n")
	t.Logf("the source grown to 2 GiB: disk.img %s bytes, same bytes as before: %t", strings.TrimSpace(grownSize), grownSum == srcSum)
	b := e.createBackup(t, fmt.Sprintf("e2e-bk-g-%d", n), src)
	var ready struct {
		Data struct{ SizeBytes int64 }
	}
	e.waitBackup(t, b, "Ready")
	e.mustCall(t, http.MethodGet, base+"/backups/"+b, nil, http.StatusOK, &ready)
	if ready.Data.SizeBytes != 2<<30 {
		t.Errorf("the backup of a volume grown to 2 GiB records %d bytes", ready.Data.SizeBytes)
	}
	restored := e.restoreFrom(t, b, fmt.Sprintf("e2e-bk-gr-%d", n))
	e.waitRestored(t, restored, "")
	if got := read(restored).SizeBytes; got != 2<<30 {
		t.Errorf("the volume made from it is %d bytes", got)
	}
	out := runDiskPod(t, core, fmt.Sprintf("e2e-bk-gread-%d", n), map[string]string{"/d": claimOf(restored)}, true,
		"sha256sum /d/disk.img | cut -d' ' -f1; stat -c %s /d/disk.img")
	sum, size, _ := strings.Cut(out, "\n")
	if sum != grownSum {
		t.Errorf("the volume made from the grown one's backup is %s, the source %s", sum, grownSum)
	}
	t.Logf("from the grown volume's backup: disk.img %s bytes in a 2 GiB volume", strings.TrimSpace(size))
}
