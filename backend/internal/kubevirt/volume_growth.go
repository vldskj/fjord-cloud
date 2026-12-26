package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// claimBytes is what CDI asks a file system claim for to hold a disk of size bytes: the size rounded up to a MiB,
// with the share overhead of it on top for the file system (containerized-data-importer@c8129be
// pkg/controller/datavolume/util.go:324, pkg/util/util.go:232-241). A disk grown to size asks for the same as one
// made at size, so the guest sees the same.
func claimBytes(size int64, overhead float64) int64 {
	const mib = int64(1) << 20
	aligned := (size + mib - 1) / mib * mib
	return int64(math.Ceil(float64(aligned) * (1 + overhead)))
}

// fileSystemOverhead reads the share of a claim CDI leaves for the file system on storageClass, from its CDIConfig.
func fileSystemOverhead(config map[string]any, storageClass string) (float64, error) {
	status, _ := config["status"].(map[string]any)
	overheads, _ := status["filesystemOverhead"].(map[string]any)
	byClass, _ := overheads["storageClass"].(map[string]any)
	value, ok := byClass[storageClass].(string)
	if !ok {
		value, ok = overheads["global"].(string)
	}
	if !ok {
		return 0, errors.New("CDIConfig says no file system overhead")
	}
	overhead, err := strconv.ParseFloat(value, 64)
	if err != nil || overhead < 0 || overhead >= 1 {
		return 0, fmt.Errorf("CDIConfig's file system overhead %q is not a share", value)
	}
	return overhead, nil
}

// claimRequest reads what a claim asks for, in bytes; false when it says nothing readable.
func claimRequest(pvc map[string]any) (int64, bool) {
	spec, _ := pvc["spec"].(map[string]any)
	resources, _ := spec["resources"].(map[string]any)
	requests, _ := resources["requests"].(map[string]any)
	return quantityBytes(requests["storage"])
}

// claimCapacity reads what a claim has been given, in bytes; false when it says nothing readable.
func claimCapacity(pvc map[string]any) (int64, bool) {
	status, _ := pvc["status"].(map[string]any)
	capacity, _ := status["capacity"].(map[string]any)
	return quantityBytes(capacity["storage"])
}

func quantityBytes(value any) (int64, bool) {
	s, ok := value.(string)
	if !ok {
		return 0, false
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, false
	}
	return q.Value(), true
}

// GrowVolumeDisks asks the cluster to grow each volume's current disk to the size the database gives the volume,
// where its claim asks for less. It never asks a claim for less than it has, and changes nothing else of a claim:
// the patch carries the claim's size alone. A volume whose disk is not there yet, or is being made, is left.
func (p *Provisioner) GrowVolumeDisks(ctx context.Context, volumes []domain.Volume) error {
	if len(volumes) == 0 {
		return nil
	}
	configs, err := p.applier.List(ctx, "cdi.kubevirt.io/v1beta1", "CDIConfig", "", "")
	if err != nil {
		return fmt.Errorf("read CDIConfig: %w", err)
	}
	if len(configs) == 0 {
		return errors.New("no CDIConfig: the room CDI leaves for the file system is not known")
	}
	overhead, err := fileSystemOverhead(configs[0], p.storageClassName)
	if err != nil {
		return err
	}
	wants := make(map[string]int64, len(volumes))
	for _, v := range volumes {
		wants[VolumeClaimName(v.ID, v.DiskGeneration)] = claimBytes(v.SizeBytes, overhead)
	}
	return p.growClaims(ctx, wants)
}

// GrowRootDisks asks the cluster to grow each VM's current root disk to the VM's root disk size, as GrowVolumeDisks
// does for volumes. Root disks are made with the pvc API, which CDI does not add to: a claim asks for the size alone.
func (p *Provisioner) GrowRootDisks(ctx context.Context, vms []domain.VirtualMachine) error {
	wants := make(map[string]int64, len(vms))
	for _, vm := range vms {
		wants[RootDiskName(vm.ID, vm.RootDiskGeneration)] = claimBytes(vm.RootDiskBytes, 0)
	}
	return p.growClaims(ctx, wants)
}

// growClaims patches each named claim that asks for less than wants says to ask for that, with its size alone. A
// claim that is not there is left: its disk is not made yet, or has gone.
func (p *Provisioner) growClaims(ctx context.Context, wants map[string]int64) error {
	if len(wants) == 0 {
		return nil
	}
	claims, err := p.applier.List(ctx, "v1", "PersistentVolumeClaim", p.namespace, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, pvc := range claims {
		name := nameOf(pvc)
		want, ok := wants[name]
		if !ok {
			continue
		}
		if has, ok := claimRequest(pvc); !ok || has >= want {
			continue
		}
		err := p.applier.Patch(ctx, map[string]any{
			"apiVersion": "v1",
			"kind":       "PersistentVolumeClaim",
			"metadata":   map[string]any{"name": name, "namespace": p.namespace},
			"spec":       map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": strconv.FormatInt(want, 10)}}},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("grow %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// diskGrowth says whether a disk is growing: its claim asks for less than size needs, or has been given less than it
// asks for. Without the overhead (known false) a claim is taken to need size alone. message is what the cluster says
// against the growth.
func diskGrowth(v domain.Volume, pvc map[string]any, overhead float64, known bool) (growing bool, message string) {
	need := v.SizeBytes
	if known {
		need = claimBytes(v.SizeBytes, overhead)
	}
	return claimGrowth(need, pvc)
}

// claimGrowth says whether a claim is growing: it asks for less than need, or has been given less than it asks for;
// message is what the cluster says against it.
func claimGrowth(need int64, pvc map[string]any) (growing bool, message string) {
	request, okRequest := claimRequest(pvc)
	capacity, okCapacity := claimCapacity(pvc)
	if !okRequest || !okCapacity {
		return false, ""
	}
	if request >= need && capacity >= request {
		return false, ""
	}
	status, _ := pvc["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	for _, c := range conditions {
		condition, _ := c.(map[string]any)
		kind, _ := condition["type"].(string)
		if (kind == "ControllerResizeError" || kind == "NodeResizeError") && condition["status"] == "True" {
			message, _ = condition["message"].(string)
		}
	}
	return true, message
}

// fileSystemOverhead reads the room CDI leaves for the file system on the reader's storage class.
func (r *StatusReader) fileSystemOverhead(ctx context.Context) (float64, error) {
	list, err := r.client.Resource(schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "cdiconfigs"}).
		List(ctx, v1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("read CDIConfig: %w", err)
	}
	if len(list.Items) == 0 {
		return 0, errors.New("no CDIConfig")
	}
	return fileSystemOverhead(list.Items[0].Object, r.storageClassName)
}

// VolumeGrowthSupported says whether disks can grow: the storage class they are made on lets them. A cluster that
// cannot be asked, or a class that is not named or not there, lets none.
func (r *StatusReader) VolumeGrowthSupported(ctx context.Context) (bool, error) {
	if r.storageClassName == "" {
		return false, nil
	}
	sc, err := r.client.Resource(schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}).
		Get(ctx, r.storageClassName, v1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	allow, _ := sc.Object["allowVolumeExpansion"].(bool)
	return allow, nil
}

// rootDiskGrowthWhereDisksGrow clears a root disk's growing where disks cannot grow, as VolumeStates does for volumes.
func (r *StatusReader) rootDiskGrowthWhereDisksGrow(ctx context.Context, detail *domain.VirtualMachineDetail) {
	if !detail.RootDiskGrowing {
		return
	}
	if ok, err := r.VolumeGrowthSupported(ctx); !ok {
		if err != nil {
			log.Printf("root disk of %s: %v; not taken for growing", detail.VirtualMachine.ID, err)
		}
		detail.RootDiskGrowing, detail.RootDiskGrowMessage = false, ""
	}
}
