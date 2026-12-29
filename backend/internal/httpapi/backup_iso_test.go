package httpapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// An ISO put in a VM while a backup of it waits, or taken out while it is copied, does not change what the backup
// reads: the root disk and volumes recorded when it was asked for, and nothing of the CD-ROM. (The Job mounts only
// those: TestVMBackupJobReadsEveryDisk.)
func TestAnISOPutInWhileABackupWaitsIsNotInTheBackup(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := t.Context()
	vm, _ := e.vm(t, "biw")
	e.snaps.halted[vm.ID] = true
	size := int64(64 << 20)
	iso, err := e.db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "biw-iso", OSType: "linux", SourceURL: "https://example.com/biw.iso",
		Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.db.SetImageCacheState(ctx, iso.ID, iso.CacheStatus, domain.ImageCacheState{CacheVolume: domain.ImageCacheVolumeName(iso.ID),
		CacheStatus: domain.ImageCacheReady, Status: "Ready"}); err != nil || !ok {
		t.Fatalf("ISO ready: %v %v", ok, err)
	}
	code, out := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"biw-b","vmId":"`+vm.ID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("back up: %d %v", code, out)
	}
	asked, err := e.db.GetBackup(ctx, "platform", data(out)["id"].(string))
	if err != nil {
		t.Fatal(err)
	}

	if code, out := e.do(t, http.MethodPut, projectBase+"/vms/"+vm.ID+"/cdrom", `{"imageId":"`+iso.ID+`"}`); code >= 300 {
		t.Fatalf("put an ISO in while the backup waits: %d %v", code, out)
	}
	// The line hands the copy the backup's row as it is (NextBackupWork), and the Job mounts only the disks it names.
	now, err := e.db.GetBackup(ctx, "platform", asked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(now.Parts, asked.Parts) || len(now.Parts) != 2 {
		t.Fatalf("the backup reads %+v, it was asked for %+v", now.Parts, asked.Parts)
	}
	for _, p := range now.Parts {
		if p.Kind != domain.BackupPartRootDisk && p.Kind != domain.BackupPartVolume {
			t.Fatalf("the backup reads a %s", p.Kind)
		}
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: now}); err != nil {
		t.Fatal(err)
	}
	// And it comes out while the backup is copied: the copy reads only the disks named above.
	if code, out := e.do(t, http.MethodDelete, projectBase+"/vms/"+vm.ID+"/cdrom", ""); code >= 300 {
		t.Fatalf("take it out while the backup is copied: %d %v", code, out)
	}
}
