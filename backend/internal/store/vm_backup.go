package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// vmBackupSchema keeps, for a VM's backup, its disks as they were when it was asked for and what it keeps of the VM.
const vmBackupSchema = `
ALTER TABLE backups
  ADD COLUMN IF NOT EXISTS parts jsonb NOT NULL DEFAULT '[]',
  ADD COLUMN IF NOT EXISTS vm_settings jsonb;
`

// vmBackupInProgress is why a VM cannot change: a backup of it waits, is copied, or is being cancelled. It is an
// ErrBackupInProgress, and names the backup.
type vmBackupInProgress struct{ name string }

func (e vmBackupInProgress) Error() string {
	return "backup " + e.name + " of this virtual machine is waiting or being made; wait for it, or cancel it"
}

func (e vmBackupInProgress) Is(target error) bool { return target == ErrBackupInProgress }

// vmBackedUp says why the VM cannot change now: a backup of it not yet copied or cancelled, or its own disks not yet
// filled from the backup it was made from.
func vmBackedUp(ctx context.Context, q queryer, vmID string) error {
	if err := vmBackupWaiting(ctx, q, vmID); err != nil {
		return err
	}
	return vmRestoring(ctx, q, vmID, false)
}

// vmBackupWaiting says whether a backup of the VM is not yet copied or cancelled.
func vmBackupWaiting(ctx context.Context, q queryer, vmID string) error {
	var name string
	err := q.QueryRow(ctx, `SELECT name FROM backups WHERE kind = 'vm' AND source_id = $1 AND status IN ('Queued', 'Running', 'Cancelling')
ORDER BY created_at LIMIT 1`, vmID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return vmBackupInProgress{name}
}

// CheckVMFree says whether a VM may be started, restarted or changed in the cluster: not while a backup of it waits
// or is copied. It holds nothing; the caller holds the VM's lock.
func (p *Postgres) CheckVMFree(ctx context.Context, projectID string, vmID string) error {
	return vmBackedUp(ctx, p.pool, vmID)
}

// CreateVMBackup records a backup of a VM, its root disk and every attached volume, to be copied when its turn comes.
// The caller has seen the VM stopped, under its lock. From now until the copy ends or is cancelled, the VM and its
// volumes stay as they are.
func (p *Postgres) CreateVMBackup(ctx context.Context, projectID string, name string, vmID string, createdBy string) (domain.Backup, error) {
	name = strings.TrimSpace(name)
	if !volumeName.MatchString(name) {
		return domain.Backup{}, ErrBackupNameInvalid
	}
	b, err := inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Backup, error) {
		vm, err := scanVirtualMachine(tx.QueryRow(ctx, vmByIDForUpdate, projectID, vmID))
		if errors.Is(err, pgx.ErrNoRows) || err == nil && vm.Status == domain.VirtualMachineDeleting {
			return domain.Backup{}, ErrNotFound
		}
		if err != nil {
			return domain.Backup{}, err
		}
		if vm.RevertingTo != "" {
			return domain.Backup{}, ErrVMReverting
		}
		if err := vmBackedUp(ctx, tx, vm.ID); err != nil {
			return domain.Backup{}, err
		}
		rows, err := tx.Query(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND vm_id = $2 ORDER BY created_at, id FOR UPDATE`, projectID, vm.ID)
		if err != nil {
			return domain.Backup{}, err
		}
		volumes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Volume, error) { return scanVolume(row) })
		if err != nil {
			return domain.Backup{}, err
		}
		parts := []domain.BackupPart{{Kind: domain.BackupPartRootDisk, Name: vm.Name, SizeBytes: vm.RootDiskBytes, DiskGeneration: vm.RootDiskGeneration}}
		size := vm.RootDiskBytes
		for _, v := range volumes {
			if v.RevertingTo != "" {
				return domain.Backup{}, ErrVolumeReverting
			}
			if v.RestoreState != "" {
				return domain.Backup{}, ErrVolumeRestoring
			}
			if err := volumeBackedUp(ctx, tx, v); err != nil {
				return domain.Backup{}, err
			}
			parts = append(parts, domain.BackupPart{Kind: domain.BackupPartVolume, VolumeID: v.ID, Name: v.Name, SizeBytes: v.SizeBytes, DiskGeneration: v.DiskGeneration})
			size += v.SizeBytes
		}
		settings := domain.BackupVM{ImageID: vm.ImageID, MachineTypeID: vm.MachineTypeID, CPU: vm.CPU, MemoryBytes: vm.MemoryBytes,
			RootDiskBytes: vm.RootDiskBytes, SubnetID: vm.SubnetID, OSType: vm.OSType, Firmware: vm.Firmware,
			Hostname: vm.GuestName()}
		encodedParts, err := json.Marshal(parts)
		if err != nil {
			return domain.Backup{}, err
		}
		encodedVM, err := json.Marshal(settings)
		if err != nil {
			return domain.Backup{}, err
		}
		return scanBackup(tx.QueryRow(ctx, `
INSERT INTO backups (id, project_id, name, kind, source_id, source_name, source_disk_generation, size_bytes, parts, vm_settings, created_by)
VALUES ($1, $2, $3, 'vm', $4, $5, $6, $7, $8, $9, $10)
RETURNING `+backupSelectColumns, newVolumeID(projectID, name), projectID, name, vm.ID, vm.Name, vm.RootDiskGeneration, size, encodedParts, encodedVM, createdBy))
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Backup{}, ErrBackupNameTaken
	}
	return b, err
}
