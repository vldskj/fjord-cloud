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
	// The DataVolume, or the claim CDI may have left of a finished one, which a new DataVolume would take up. What is
	// listed says when it was made and from what, for the log.
	for _, kind := range []struct{ apiVersion, kind string }{{"cdi.kubevirt.io/v1beta1", "DataVolume"}, {"v1", "PersistentVolumeClaim"}} {
		objects, err := p.applier.List(ctx, kind.apiVersion, kind.kind, p.namespace, "")
		if err != nil {
			return err
		}
		for _, obj := range objects {
			if nameOf(obj) == name {
				return diskInTheWay(fmt.Errorf("%s: %w", describeDisk(kind.kind, obj), ErrMadeElsewhere))
			}
		}
	}
	err := p.applier.Create(ctx, dv)
	if errors.Is(err, ErrMadeElsewhere) {
		return diskInTheWay(err)
	}
	return err
}

func diskInTheWay(err error) error {
	log.Printf("disks: %v; the database does not know it, so it is left as it is for a person to look at", err)
	return err
}

// describeDisk says what a disk is, for a person to tell where it came from: its kind and name, when it was made, and
// what it was made from.
func describeDisk(kind string, obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	out := kind + " " + nameOf(obj)
	if made, ok := meta["creationTimestamp"].(string); ok && made != "" {
		out += ", made " + made
	}
	spec, _ := obj["spec"].(map[string]any)
	source, _ := spec["source"].(map[string]any)
	switch {
	case source["snapshot"] != nil:
		snapshot, _ := source["snapshot"].(map[string]any)
		out += fmt.Sprintf(", from snapshot %v", snapshot["name"])
	case source["blank"] != nil:
		out += ", blank"
	case spec["dataSource"] != nil:
		from, _ := spec["dataSource"].(map[string]any)
		out += fmt.Sprintf(", from %v %v", from["kind"], from["name"])
	}
	return out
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
