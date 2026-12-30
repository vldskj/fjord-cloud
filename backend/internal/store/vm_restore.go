package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// vmRestoreSchema keeps, for a VM made from a backup, the backup and where the filling of its disks is.
const vmRestoreSchema = `
ALTER TABLE virtual_machines
  ADD COLUMN IF NOT EXISTS source_backup_id text,
  ADD COLUMN IF NOT EXISTS restore_state text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS restore_error text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS guest_hostname text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS virtual_machines_restoring ON virtual_machines (restore_state, project_id, created_at) WHERE restore_state <> '';
`

var (
	// ErrRestoredVMNameInvalid is returned for the name of a VM made from a backup that is not a lowercase DNS label:
	// its volumes may be named after it.
	ErrRestoredVMNameInvalid = errors.New("the name must be lowercase letters, digits and hyphens, starting and ending with a letter or digit")
	// ErrVMRestoring is returned for a change to a VM whose disks are not yet filled from its backup, or are held or
	// failed after.
	ErrVMRestoring = errors.New("the virtual machine is being made from a backup")
	// ErrBackupNotVM is returned when a VM is to be made from a backup of a volume.
	ErrBackupNotVM = errors.New("the backup is of a volume, not of a virtual machine")
	// ErrBackupNotVolume is returned when a volume is to be made from a backup of a VM.
	ErrBackupNotVolume = errors.New("the backup is of a virtual machine, not of a volume")
	// ErrBackupImageGone is returned when the image a backed-up VM was made from is no longer there to name.
	ErrBackupImageGone = errors.New("the image the virtual machine was made from was deleted")
)

// vmRestoreRefused names how a VM's restore keeps it from changing. Why it is held or failed is left out: those are the
// line's words, for admins, and the VM's restoreReason says why.
type vmRestoreRefused struct{ state string }

func (e vmRestoreRefused) Error() string {
	switch e.state {
	case domain.RestoreHeld:
		return "the virtual machine is held after it was made from its backup; keep it as it is, or delete it"
	case domain.RestoreFailed:
		return "the virtual machine could not be made from its backup; delete it"
	}
	return "the virtual machine is being made from its backup; wait for it, or cancel it"
}

func (e vmRestoreRefused) Is(target error) bool { return target == ErrVMRestoring }

// vmRestoring says whether a VM made from a backup cannot change yet. With ended, one whose filling ended held or
// failed may (to be deleted).
func vmRestoring(ctx context.Context, q queryer, vmID string, ended bool) error {
	var state string
	err := q.QueryRow(ctx, `SELECT restore_state FROM virtual_machines WHERE id = $1`, vmID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && state == "" {
		return nil
	}
	if err != nil {
		return err
	}
	if ended && (state == domain.RestoreHeld || state == domain.RestoreFailed) {
		return nil
	}
	return vmRestoreRefused{state}
}

// CreateVMFromBackup records a VM to be made from a ready backup of a VM, with blank disks the line fills in its turn:
// the backed-up VM's size, image, firmware and OS, and a volume for each backed-up volume, attached in the backup's
// order. Each volume keeps its backed-up name, or when that is taken, the name followed by the VM's.
func (p *Postgres) CreateVMFromBackup(ctx context.Context, projectID string, input domain.RestoreVMInput, b domain.Backup) (domain.VirtualMachineProvisioningPlan, error) {
	var none domain.VirtualMachineProvisioningPlan
	name := strings.TrimSpace(input.Name)
	if !volumeName.MatchString(name) {
		return none, ErrRestoredVMNameInvalid
	}
	if b.Kind != domain.BackupKindVM {
		return none, ErrBackupNotVM
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx)
	quota, err := beginQuota(ctx, tx, projectID)
	if err != nil {
		return none, err
	}
	b, err = scanBackup(tx.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE project_id = $1 AND id = $2 FOR SHARE`, projectID, b.ID))
	if err != nil {
		return none, err
	}
	if b.Status != domain.BackupReady {
		return none, ErrBackupNotReady
	}
	if b.VM == nil || len(b.Parts) == 0 || b.Parts[0].Kind != domain.BackupPartRootDisk {
		return none, ErrBackupNotVM
	}
	image, err := imageForVM(ctx, tx, projectID, b.VM.ImageID)
	if errors.Is(err, ErrImageNotFound) {
		return none, ErrBackupImageGone
	}
	if err != nil {
		return none, err
	}
	subnet, err := readVMSubnet(ctx, tx, projectID, strings.TrimSpace(input.SubnetID))
	if err != nil {
		return none, err
	}
	// The machine type is named while there is one; the size is the backup's either way.
	var machineTypeID *string
	if b.VM.MachineTypeID != "" {
		var id string
		err := tx.QueryRow(ctx, `SELECT id FROM machine_types WHERE id = $1`, b.VM.MachineTypeID).Scan(&id)
		if err == nil {
			machineTypeID = &id
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
	}
	vm, err := scanVirtualMachine(tx.QueryRow(ctx, `
INSERT INTO virtual_machines (id, project_id, name, image_id, machine_type_id, subnet_id, status, cpu, memory_bytes, root_disk_bytes,
  os_type, firmware, source_backup_id, restore_state, guest_hostname)
VALUES ($1, $2, $3, $4, $5, $6, 'Provisioning', $7, $8, $9, $10, $11, $12, 'Queued', $13)
RETURNING `+vmSelectColumns, makeVirtualMachineID(projectID, name), projectID, name, image.ID, machineTypeID,
		nullableString(strings.TrimSpace(input.SubnetID)), b.VM.CPU, b.VM.MemoryBytes, b.Parts[0].SizeBytes, b.VM.OSType, b.VM.Firmware, b.ID,
		cmp.Or(b.VM.Hostname, domain.VMGuestName(b.SourceID))))
	if isUniqueViolation(err) {
		return none, ErrVirtualMachineNameTaken
	}
	if err != nil {
		return none, err
	}
	groups, err := attachVMNetwork(ctx, tx, projectID, vm.ID, subnet, input.PrivateIP, input.SecurityGroupIDs)
	if err != nil {
		return none, err
	}
	var volumes []domain.Volume
	for i, part := range b.Parts[1:] {
		volumeName, err := freeVolumeName(ctx, tx, projectID, part.Name, name)
		if err != nil {
			return none, err
		}
		// Made one after the other, so they are attached in the backup's order.
		v, err := scanVolume(tx.QueryRow(ctx, `
INSERT INTO volumes (id, project_id, name, size_bytes, vm_id, source_backup_id, restore_state, created_at)
VALUES ($1, $2, $3, $4, $5, $6, 'Queued', now() + $7::interval)
RETURNING `+volumeSelectColumns, newVolumeID(projectID, volumeName), projectID, volumeName, part.SizeBytes, vm.ID, b.ID,
			fmt.Sprintf("%d milliseconds", i)))
		if err != nil {
			return none, err
		}
		volumes = append(volumes, v)
	}
	if err := quota.check(ctx, tx); err != nil {
		return none, err
	}
	if err := tx.Commit(ctx); err != nil {
		return none, err
	}
	return domain.VirtualMachineProvisioningPlan{VirtualMachine: vm, Image: image, Subnet: subnet, PrivateIP: input.PrivateIP,
		SecurityGroups: groups, Volumes: volumes, FromBackup: true}, nil
}

// freeVolumeName is name when the project has no volume of it, and otherwise name followed by the VM's.
func freeVolumeName(ctx context.Context, tx pgx.Tx, projectID, name, vmName string) (string, error) {
	for _, candidate := range []string{name, strings.TrimRight(trimTo(name+"-"+vmName, 63), "-")} {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM volumes WHERE project_id = $1 AND name = $2)`, projectID, candidate).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrVolumeNameTaken, name)
}

func trimTo(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// vmRestoreVolumes are the volumes a VM's restore fills: those attached to it and made from its backup.
const vmRestoreVolumes = `vm_id = $1 AND source_backup_id = (SELECT source_backup_id FROM virtual_machines WHERE id = $1)`

// setVMRestore moves a VM's restore, and its volumes', from one of the states in from: set is what to SET. It says
// whether the VM was in one of them.
func setVMRestore(ctx context.Context, tx pgx.Tx, vmID, set string, from []string, args ...any) (bool, error) {
	all := append([]any{vmID, from}, args...)
	tag, err := tx.Exec(ctx, `UPDATE volumes SET `+set+` WHERE `+vmRestoreVolumes+` AND restore_state = ANY($2)`, all...)
	if err != nil {
		return false, err
	}
	tag, err = tx.Exec(ctx, `UPDATE virtual_machines SET `+set+` WHERE id = $1 AND restore_state = ANY($2)`, all...)
	return err == nil && tag.RowsAffected() > 0, err
}

var restoreOngoing = []string{domain.RestoreRunning, domain.RestoreCancelling}

// FinishVMRestore ends the filling of a VM's disks whose pod is gone, as FinishRestore does a volume's.
func (p *Postgres) FinishVMRestore(ctx context.Context, vmID string, failure string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := setVMRestore(ctx, tx, vmID, `
  restore_state = CASE WHEN restore_state = 'Cancelling' OR $3 <> '' THEN 'Failed' ELSE '' END,
  restore_error = CASE WHEN restore_state = 'Cancelling' THEN '`+RestoreCancelled+`' ELSE $3 END`, restoreOngoing, failure); err != nil {
			return err
		}
		return freeLine(ctx, tx, vmID)
	})
}

// HoldVMRestore ends the line's filling of a VM whose disks may hold data they were not filled with: it is kept, held.
func (p *Postgres) HoldVMRestore(ctx context.Context, vmID string, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := setVMRestore(ctx, tx, vmID, `restore_state = 'Held', restore_error = $3`, restoreOngoing, why); err != nil {
			return err
		}
		return freeLine(ctx, tx, vmID)
	})
}

// HoldQueuedVMRestore holds a VM that waits to be filled and may hold data, as a disk of it is found in use.
func (p *Postgres) HoldQueuedVMRestore(ctx context.Context, vmID string, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		_, err := setVMRestore(ctx, tx, vmID, `restore_state = 'Held', restore_error = $3`, []string{domain.RestoreQueued}, why)
		return err
	})
}

// FailQueuedVMRestore fails a VM that waits to be filled and cannot be, without the line's slot.
func (p *Postgres) FailQueuedVMRestore(ctx context.Context, vmID string, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		_, err := setVMRestore(ctx, tx, vmID, `restore_state = 'Failed', restore_error = $3`, []string{domain.RestoreQueued}, why)
		return err
	})
}

// AcceptVMRestore keeps a held VM as it is, for its owner who has looked at it: it is then a VM like any other.
func (p *Postgres) AcceptVMRestore(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error) {
	return p.moveVMRestore(ctx, projectID, vmID, `restore_state = '', restore_error = ''`, []string{domain.RestoreHeld}, ErrVMRestoring)
}

// CancelVMRestore asks for the filling of a VM's disks to stop. A VM still waiting is left for the caller to delete at
// once; one being filled is marked Cancelling, and the line stops its pod.
func (p *Postgres) CancelVMRestore(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error) {
	return p.moveVMRestore(ctx, projectID, vmID, `restore_state = CASE WHEN restore_state = 'Running' THEN 'Cancelling' ELSE restore_state END`,
		[]string{domain.RestoreQueued, domain.RestoreRunning, domain.RestoreCancelling}, ErrRestoreNotRunning)
}

// moveVMRestore moves a VM of the project from a restore state in from, and fails with notThere when it is in none.
func (p *Postgres) moveVMRestore(ctx context.Context, projectID, vmID, set string, from []string, notThere error) (domain.VirtualMachine, error) {
	var vm domain.VirtualMachine
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var err error
		if vm, err = scanVirtualMachine(tx.QueryRow(ctx, vmByIDForUpdate, projectID, vmID)); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		moved, err := setVMRestore(ctx, tx, vmID, set, from)
		if err != nil {
			return err
		}
		if !moved {
			return notThere
		}
		vm, err = scanVirtualMachine(tx.QueryRow(ctx, vmByIDForUpdate, projectID, vmID))
		return err
	})
	return vm, err
}

// vmRestoreWork reads what a VM's restore works on: the VM, its volumes in order, and its backup.
func (p *Postgres) vmRestoreWork(ctx context.Context, q queryer, vmID string) (domain.VirtualMachine, []domain.Volume, domain.Backup, error) {
	vm, err := scanVirtualMachine(q.QueryRow(ctx, `SELECT `+vmSelectColumns+` FROM virtual_machines WHERE id = $1`, vmID))
	if err != nil {
		return vm, nil, domain.Backup{}, notFound(err)
	}
	volumes, err := p.listVolumes(ctx, `WHERE `+vmRestoreVolumes+` ORDER BY created_at, id`, vmID)
	if err != nil {
		return vm, nil, domain.Backup{}, err
	}
	b, err := p.GetBackup(ctx, vm.ProjectID, vm.SourceBackupID)
	return vm, volumes, b, err
}

// ageOf is how long ago a row was made, by the database's clock.
func ageOf(ctx context.Context, q queryer, table, id string) (time.Duration, error) {
	var age *float64
	err := q.QueryRow(ctx, `SELECT extract(epoch FROM now() - created_at)::float8 FROM `+table+` WHERE id = $1`, id).Scan(&age)
	return seconds(age), err
}

// ListUnfinishedVMRestores returns the VMs still to be filled from a backup, being filled, or being cancelled, each
// with its volumes and backup.
func (p *Postgres) ListUnfinishedVMRestores(ctx context.Context) ([]domain.BackupWork, error) {
	rows, err := p.pool.Query(ctx, `SELECT id FROM virtual_machines WHERE restore_state IN ('Queued', 'Running', 'Cancelling') ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var works []domain.BackupWork
	for _, id := range ids {
		vm, volumes, b, err := p.vmRestoreWork(ctx, p.pool, id)
		if err != nil {
			return nil, err
		}
		works = append(works, domain.BackupWork{Kind: BackupWorkRestoreVM, Backup: b, VM: vm, Volumes: volumes})
	}
	return works, nil
}
