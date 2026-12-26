package kubevirt

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ErrMadeElsewhere is in the error of Create when an object of the same name is in the cluster and was not made
// by the same attempt.
var ErrMadeElsewhere = errors.New("is in the cluster already, made by something else")

const (
	// attemptAnnotation tells one attempt to make an object from another.
	attemptAnnotation = "fjord-cloud.io/attempt"
	// keptAnnotation marks a disk found in the way of a new one, never to be taken for stale.
	keptAnnotation = "fjord-cloud.io/kept"
)

// sameAttempt says whether current was made by the attempt that wants to make wanted.
func sameAttempt(current, wanted map[string]any) bool {
	attempt, _ := metadataOf(wanted, "annotations")[attemptAnnotation].(string)
	return attempt != "" && metadataOf(current, "annotations")[attemptAnnotation] == attempt
}

// keptInTheWay says whether a disk was found in the way of a new one, and logs it once an hour.
func keptInTheWay(dv *unstructured.Unstructured) bool {
	if dv == nil {
		return false
	}
	if _, ok := dv.GetAnnotations()[keptAnnotation]; !ok {
		return false
	}
	keptDisks.note(dv.GetName(), "was in the way of a new disk; left as it is")
	return true
}

// createNewDisk makes a disk that must not be in the cluster yet, as a revert's: one of its name already there,
// as when the database was restored from a backup older than the disk, holds what was written to it, not what the
// new disk is to hold. Then it fails with ErrMadeElsewhere, and the disk in the way is marked to be kept; the next
// attempt takes the next number.
func (p *Provisioner) createNewDisk(ctx context.Context, dv map[string]any) error {
	name := nameOf(dv)
	// CDI may have let go of a finished DataVolume and left its claim, which a new DataVolume would take up.
	claims, err := p.applier.List(ctx, "v1", "PersistentVolumeClaim", p.namespace, "")
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if nameOf(claim) == name {
			return p.keepDisk(ctx, name, fmt.Errorf("claim %s: %w", name, ErrMadeElsewhere))
		}
	}
	meta := dv["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		meta["annotations"] = annotations
	}
	annotations[attemptAnnotation] = strings.ToLower(rand.Text())
	if err := p.applier.Create(ctx, dv); errors.Is(err, ErrMadeElsewhere) {
		return p.keepDisk(ctx, name, err)
	} else if err != nil {
		return err
	}
	return nil
}

// keepDisk marks the disk in the way of a new one to be kept, logs it, and returns err.
func (p *Provisioner) keepDisk(ctx context.Context, name string, err error) error {
	log.Printf("disks: %s is in the cluster already, though the database does not know it; it is kept", name)
	patch := map[string]any{"annotations": map[string]any{keptAnnotation: "in the way of a new disk"}, "name": name, "namespace": p.namespace}
	var errs []error
	for _, kind := range []struct{ apiVersion, kind string }{{"cdi.kubevirt.io/v1beta1", "DataVolume"}, {"v1", "PersistentVolumeClaim"}} {
		meta := map[string]any{}
		for k, v := range patch {
			meta[k] = v
		}
		if perr := p.applier.Patch(ctx, map[string]any{"apiVersion": kind.apiVersion, "kind": kind.kind, "metadata": meta}); perr != nil && !apierrors.IsNotFound(perr) {
			errs = append(errs, perr)
		}
	}
	if perr := errors.Join(errs...); perr != nil {
		log.Printf("disks: mark %s to be kept: %v", name, perr)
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
