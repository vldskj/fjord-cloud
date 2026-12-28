package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// ErrVolumeNotLarger is returned when a volume is asked to grow to its size or less: a disk never shrinks.
var ErrVolumeNotLarger = errors.New("the new size must be larger than the volume's size")

// GrowVolume records a volume's larger size, checked against its project's limits in the same transaction. The
// cluster is asked for the size after this commits; until its disk has it, the volume is growing, and what failed
// to ask is asked again (ListAllVolumes).
func (p *Postgres) GrowVolume(ctx context.Context, projectID string, id string, sizeBytes int64) (domain.Volume, error) {
	if sizeBytes > int64(domain.VolumeMaxGiB)<<30 {
		return domain.Volume{}, ErrVolumeSizeOutOfRange
	}
	return inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Volume, error) {
		v, err := scanVolume(tx.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id))
		if err != nil {
			return domain.Volume{}, err
		}
		if v.RevertingTo != "" {
			return domain.Volume{}, ErrVolumeReverting
		}
		// Not while a backup reads it or a restore fills it, or one that failed or is held waits for its owner: the
		// copy would not match the disk, or the filling not fit it.
		if v.RestoreState != "" {
			return domain.Volume{}, ErrVolumeRestoring
		}
		if err := volumeBackedUp(ctx, tx, v); err != nil {
			return domain.Volume{}, err
		}
		if sizeBytes <= v.SizeBytes {
			return domain.Volume{}, ErrVolumeNotLarger
		}
		return scanVolume(tx.QueryRow(ctx, `UPDATE volumes SET size_bytes = $2 WHERE id = $1 RETURNING `+volumeSelectColumns, id, sizeBytes))
	})
}

// ListAllVolumes returns every project's volumes.
func (p *Postgres) ListAllVolumes(ctx context.Context) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `ORDER BY created_at, id`)
}

var (
	// ErrRootDiskTooLarge is returned for a root disk larger than a disk can be.
	ErrRootDiskTooLarge = errors.New("a root disk can be at most 1024 GiB")
	// ErrVMDeleting is returned for a change to a VM being deleted.
	ErrVMDeleting = errors.New("the virtual machine is being deleted")
)

// GrowRootDisk records a VM's larger root disk size, checked against its project's limits in the same transaction,
// as GrowVolume does for volumes.
func (p *Postgres) GrowRootDisk(ctx context.Context, projectID string, vmID string, sizeBytes int64) (domain.VirtualMachine, error) {
	if sizeBytes > int64(domain.VolumeMaxGiB)<<30 {
		return domain.VirtualMachine{}, ErrRootDiskTooLarge
	}
	return inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.VirtualMachine, error) {
		vm, err := scanVirtualMachine(tx.QueryRow(ctx, `SELECT `+vmSelectColumns+` FROM virtual_machines WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, vmID))
		if err != nil {
			return domain.VirtualMachine{}, notFound(err)
		}
		switch {
		case vm.Status == domain.VirtualMachineDeleting:
			return domain.VirtualMachine{}, ErrVMDeleting
		case vm.RevertingTo != "":
			return domain.VirtualMachine{}, ErrVMReverting
		case sizeBytes <= vm.RootDiskBytes:
			return domain.VirtualMachine{}, ErrVolumeNotLarger
		}
		// As for volumes: not while a backup of the VM reads it, or while it is filled from one.
		if err := vmBackedUp(ctx, tx, vm.ID); err != nil {
			return domain.VirtualMachine{}, err
		}
		return scanVirtualMachine(tx.QueryRow(ctx, `UPDATE virtual_machines SET root_disk_bytes = $2 WHERE id = $1 RETURNING `+vmSelectColumns, vmID, sizeBytes))
	})
}

// ListAllVirtualMachines returns every project's VMs.
func (p *Postgres) ListAllVirtualMachines(ctx context.Context) ([]domain.VirtualMachine, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+vmSelectColumns+` FROM virtual_machines ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vms := []domain.VirtualMachine{}
	for rows.Next() {
		vm, err := scanVirtualMachine(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}
