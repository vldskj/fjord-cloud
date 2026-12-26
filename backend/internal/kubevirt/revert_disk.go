package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// ErrMadeElsewhere is in the error of Create when an object of the same name is in the cluster already.
var ErrMadeElsewhere = domain.ErrDiskInTheWay

// createNewDisk makes a disk that must not be in the cluster yet, as a revert's: one of its name already there, as
// when the database was restored from a backup older than the disk, holds what was written to it, not what the new
// disk is to hold. Then it fails with ErrMadeElsewhere and leaves the disk as it is, for a person to look at.
func (p *Provisioner) createNewDisk(ctx context.Context, dv map[string]any) error {
	name := nameOf(dv)
	// CDI may have let go of a finished DataVolume and left its claim, which a new DataVolume would take up.
	claims, err := p.applier.List(ctx, "v1", "PersistentVolumeClaim", p.namespace, "")
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if nameOf(claim) == name {
			err = fmt.Errorf("claim %s: %w", name, ErrMadeElsewhere)
		}
	}
	if err == nil {
		err = p.applier.Create(ctx, dv)
	}
	if errors.Is(err, ErrMadeElsewhere) {
		log.Printf("disks: %s is in the cluster already, though the database does not know it; left as it is, a person should look at it", name)
	}
	return err
}

func metadataOf(obj map[string]any, key string) map[string]any {
	meta, _ := obj["metadata"].(map[string]any)
	values, _ := meta[key].(map[string]any)
	return values
}

func nameOf(obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return name
}
