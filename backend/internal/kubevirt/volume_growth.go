package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const mib = int64(1) << 20

// claimBytes is what CDI asks a file system claim for to hold a disk of size bytes: the size rounded up to a MiB,
// with the share overhead of it on top for the file system (containerized-data-importer@c8129be
// pkg/controller/datavolume/util.go:324, pkg/util/util.go:232-241). A disk grown to size asks for the same as one
// made at size, so the guest sees the same.
func claimBytes(size int64, overhead float64) int64 {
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

// claimPatchTimeout is how long asking one claim for more may take, so that one the cluster does not answer for holds
// up no other.
var claimPatchTimeout = 10 * time.Second

const (
	// growthReadTimeout is how long the reads that tell how disks grow may take, beside a list of volumes.
	growthReadTimeout = 5 * time.Second
	// growthSettingsFor is how long what CDIConfig and the storage class say is kept before they are read again.
	growthSettingsFor = 30 * time.Second
	// growthFailureFor is how long a failed read of them is kept, so that a cluster that does not answer is not
	// asked again by every request.
	growthFailureFor = 5 * time.Second
)

// ErrRowGone is what reading a disk's row again says when the row is gone: its claim is left, as nothing is to grow.
var ErrRowGone = errors.New("the row is gone")

// ErrDiskStays is what it says when the disk must stay as it is for now: its claim is left too, for a later round.
var ErrDiskStays = errors.New("the disk stays as it is for now")

// claimWant is what one claim is to be asked for.
type claimWant struct {
	what string // the disk, for logs
	want int64  // what the claim is to ask for, as the database says
	// over is a request at or above which the disk is larger than the database says: a database restored from a
	// backup older than the disk.
	over int64
	// again reads, just before the claim is asked, what it is to ask for now; false leaves the claim, as the disk
	// went, or is another than the one read before. An error is a row that could not be read.
	again func(ctx context.Context) (int64, bool, error)
}

// rowRead is again's answer to a row that could not be read: one that is gone, or whose disk stays, leaves its claim.
// Any other failure is an error, so that a round that read nothing is not taken for done.
func rowRead(err error) (int64, bool, error) {
	if errors.Is(err, ErrRowGone) || errors.Is(err, ErrDiskStays) {
		return 0, false, nil
	}
	return 0, false, fmt.Errorf("read the row again: %w", err)
}

// GrowVolumeDisks asks the cluster to grow each volume's current disk to the size the database gives the volume,
// where its claim asks for less. It never asks a claim for less than it has, and changes nothing else of a claim:
// the patch carries the claim's size and its uid alone, so a claim made again under the same name is refused by the
// cluster. Just before each claim is asked, current reads the volume again: a volume that went, or whose disk is
// another, is left.
func (p *Provisioner) GrowVolumeDisks(ctx context.Context, volumes []domain.Volume, current func(context.Context, domain.Volume) (domain.Volume, error)) error {
	if len(volumes) == 0 {
		p.forgetConflicts(volumeSide, nil)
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
	wants := make(map[string]claimWant, len(volumes))
	for _, v := range volumes {
		wants[VolumeClaimName(v.ID, v.DiskGeneration)] = claimWant{
			what: "volume " + v.ID,
			want: claimBytes(v.SizeBytes, overhead),
			over: claimBytes(v.SizeBytes+mib, overhead),
			again: func(ctx context.Context) (int64, bool, error) {
				now, err := current(ctx, v)
				if err != nil {
					return rowRead(err)
				}
				if now.DiskGeneration != v.DiskGeneration || !now.CreatedAt.Equal(v.CreatedAt) {
					return 0, false, nil
				}
				return claimBytes(now.SizeBytes, overhead), true, nil
			},
		}
	}
	return p.growClaims(ctx, volumeSide, wants)
}

// GrowRootDisks asks the cluster to grow each VM's current root disk to the VM's root disk size, as GrowVolumeDisks
// does for volumes. Root disks are made with the pvc API, which CDI does not add to: a claim asks for the size alone.
func (p *Provisioner) GrowRootDisks(ctx context.Context, vms []domain.VirtualMachine, current func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error {
	wants := make(map[string]claimWant, len(vms))
	for _, vm := range vms {
		wants[RootDiskName(vm.ID, vm.RootDiskGeneration)] = claimWant{
			what: "root disk of " + vm.ID,
			want: claimBytes(vm.RootDiskBytes, 0),
			over: claimBytes(vm.RootDiskBytes+mib, 0),
			again: func(ctx context.Context) (int64, bool, error) {
				now, err := current(ctx, vm)
				if err != nil {
					return rowRead(err)
				}
				if now.RootDiskGeneration != vm.RootDiskGeneration || !now.CreatedAt.Equal(vm.CreatedAt) {
					return 0, false, nil
				}
				return claimBytes(now.RootDiskBytes, 0), true, nil
			},
		}
	}
	return p.growClaims(ctx, rootDiskSide, wants)
}

// growSide is what a round of growClaims grows: volumes or root disks.
type growSide string

const (
	volumeSide   growSide = "volumes"
	rootDiskSide growSide = "root disks"
)

// growClaims patches each named claim that asks for less than wants says to ask for that, one at a time with a time
// limit of its own. A claim that is not there is left: its disk is not made yet, or has gone. A claim that asks for
// more than the database says is logged once, and left.
func (p *Provisioner) growClaims(ctx context.Context, side growSide, wants map[string]claimWant) error {
	if len(wants) == 0 {
		p.forgetConflicts(side, nil)
		return nil
	}
	claims, err := p.applier.List(ctx, "v1", "PersistentVolumeClaim", p.namespace, "")
	if err != nil {
		return err
	}
	type grow struct {
		name    string
		uid     types.UID
		version string
		has     int64
		w       claimWant
	}
	var grows []grow
	for _, pvc := range claims {
		name := nameOf(pvc)
		w, ok := wants[name]
		if !ok {
			continue
		}
		has, ok := claimRequest(pvc)
		if !ok {
			continue
		}
		if has >= w.over {
			if _, told := p.toldLarger.LoadOrStore(name+"/"+strconv.FormatInt(has, 10), true); !told {
				log.Printf("grow disks: %s asks for %d bytes, more than the database says (%d): the database may be older "+
					"than the disk; see docs/infra/volume-growth.md", w.what, has, w.want)
			}
			continue
		}
		if has >= w.want {
			continue
		}
		claim := &unstructured.Unstructured{Object: pvc}
		grows = append(grows, grow{name, claim.GetUID(), claim.GetResourceVersion(), has, w})
	}
	asked := make(map[string]bool, len(grows))
	for _, g := range grows {
		asked[conflictKey(g.name, g.uid)] = true
	}
	p.forgetConflicts(side, asked)
	if len(grows) == 0 {
		return nil
	}
	// Each round begins one claim further on, so that claims the cluster does not answer for take turns in front.
	sort.Slice(grows, func(i, j int) bool { return grows[i].name < grows[j].name })
	turn := int(p.growTurn.Add(1) % uint64(len(grows)))
	grows = append(grows[turn:], grows[:turn]...)
	var errs []error
	for _, g := range grows {
		if err := p.growClaim(ctx, side, g.name, g.uid, g.version, g.has, g.w); err != nil {
			errs = append(errs, fmt.Errorf("grow %s: %w", g.w.what, err))
		}
	}
	return errors.Join(errs...)
}

func (p *Provisioner) growClaim(ctx context.Context, side growSide, name string, uid types.UID, version string, has int64, w claimWant) error {
	ctx, cancel := context.WithTimeout(ctx, claimPatchTimeout)
	defer cancel()
	want, ok, err := w.again(ctx)
	if err != nil || !ok || has >= want {
		return err
	}
	metadata := map[string]any{"name": name, "namespace": p.namespace, "uid": string(uid)}
	if version != "" {
		// The claim as it was read: a patch that arrives late, after the claim was asked for more, is refused.
		metadata["resourceVersion"] = version
	}
	err = p.applier.Patch(ctx, map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		// The uid cannot change, so the cluster refuses this for another claim of the same name.
		"metadata": metadata,
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": strconv.FormatInt(want, 10)}}},
	})
	if apierrors.IsConflict(err) {
		// Changed since it was read: the next round reads it again, unless that keeps happening.
		if n := p.countConflict(side, name, uid); n >= conflictsToFail {
			return fmt.Errorf("the claim changed before each of the last %d grows: %w", n, err)
		}
		return nil
	}
	if err == nil {
		p.forgetConflict(side, name, uid)
	}
	return err
}

// conflictsToFail is how many rounds in a row a claim may change under its grow before that is a failure.
const conflictsToFail = 3

func conflictKey(name string, uid types.UID) string { return name + "/" + string(uid) }

func (p *Provisioner) countConflict(side growSide, name string, uid types.UID) int {
	p.conflictsMu.Lock()
	defer p.conflictsMu.Unlock()
	if p.conflicts == nil {
		p.conflicts = map[growSide]map[string]int{}
	}
	if p.conflicts[side] == nil {
		p.conflicts[side] = map[string]int{}
	}
	p.conflicts[side][conflictKey(name, uid)]++
	return p.conflicts[side][conflictKey(name, uid)]
}

func (p *Provisioner) forgetConflict(side growSide, name string, uid types.UID) {
	p.conflictsMu.Lock()
	defer p.conflictsMu.Unlock()
	delete(p.conflicts[side], conflictKey(name, uid))
}

// forgetConflicts counts again from nothing for each claim of side that this round does not ask to grow: its row or
// its claim is gone, it was made again, or it needs no more.
func (p *Provisioner) forgetConflicts(side growSide, asked map[string]bool) {
	p.conflictsMu.Lock()
	defer p.conflictsMu.Unlock()
	for key := range p.conflicts[side] {
		if !asked[key] {
			delete(p.conflicts[side], key)
		}
	}
}

// diskBytes is the largest disk, in whole MiB, that a claim asking for request holds: the inverse of claimBytes.
func diskBytes(request int64, overhead float64) int64 {
	size := int64(float64(request)/(1+overhead)) / mib * mib
	for claimBytes(size+mib, overhead) <= request {
		size += mib
	}
	for size > 0 && claimBytes(size, overhead) > request {
		size -= mib
	}
	return size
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

// growthSettings reads whether disks can grow on the reader's storage class and the room CDI leaves for the file system
// there, keeping both for a while: they change seldom, and a list of volumes reads them each time.
func (r *StatusReader) growthSettings(ctx context.Context) (growable bool, overhead float64, overheadErr error, err error) {
	r.settingsMu.Lock()
	keep := growthSettingsFor
	if r.settingsErr != nil {
		keep = growthFailureFor
	}
	if r.settingsReading == nil && !r.settingsRead.IsZero() && time.Since(r.settingsRead) < keep {
		defer r.settingsMu.Unlock()
		return r.growable, r.overhead, r.overheadErr, r.settingsErr
	}
	reading := r.settingsReading
	if reading == nil {
		// One reads for all: those asking meanwhile wait for it, not each for a read of their own.
		reading = make(chan struct{})
		r.settingsReading = reading
		go r.readGrowthSettings(context.WithoutCancel(ctx), reading)
	}
	r.settingsMu.Unlock()
	select {
	case <-reading:
	case <-ctx.Done():
		return false, 0, nil, ctx.Err()
	}
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()
	return r.growable, r.overhead, r.overheadErr, r.settingsErr
}

// readGrowthSettings reads the class and CDIConfig with a time limit of its own and a context no caller can cancel,
// so that a request given up on leaves no error behind for the others, and closes done.
func (r *StatusReader) readGrowthSettings(ctx context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, growthReadTimeout)
	defer cancel()
	growable, err := r.readGrowable(ctx)
	var overhead float64
	var overheadErr error
	if err == nil {
		overhead, overheadErr = r.readOverhead(ctx)
	}
	r.settingsMu.Lock()
	r.growable, r.settingsErr, r.overhead, r.overheadErr = growable, err, overhead, overheadErr
	r.settingsRead, r.settingsReading = time.Now(), nil
	r.settingsMu.Unlock()
	close(done)
}

// readOverhead reads the room CDI leaves for the file system on the reader's storage class.
func (r *StatusReader) readOverhead(ctx context.Context) (float64, error) {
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
	growable, _, _, err := r.growthSettings(ctx)
	return growable && err == nil, err
}

func (r *StatusReader) readGrowable(ctx context.Context) (bool, error) {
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

// VolumeDiskBytes is how large a volume's current disk is, as its claim asks: false when that is not known.
func (r *StatusReader) VolumeDiskBytes(ctx context.Context, v domain.Volume) (int64, bool) {
	_, overhead, overheadErr, err := r.growthSettings(ctx)
	if err != nil || overheadErr != nil {
		return 0, false
	}
	request, ok := r.claimRequestOf(ctx, VolumeClaimName(v.ID, v.DiskGeneration))
	if !ok {
		return 0, false
	}
	return diskBytes(request, overhead), true
}

// RootDiskBytes is how large a VM's current root disk is, as its claim asks: false when that is not known.
func (r *StatusReader) RootDiskBytes(ctx context.Context, vm domain.VirtualMachine) (int64, bool) {
	request, ok := r.claimRequestOf(ctx, RootDiskName(vm.ID, vm.RootDiskGeneration))
	if !ok {
		return 0, false
	}
	return diskBytes(request, 0), true
}

func (r *StatusReader) claimRequestOf(ctx context.Context, name string) (int64, bool) {
	ctx, cancel := context.WithTimeout(ctx, growthReadTimeout)
	defer cancel()
	pvc, err := r.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}).
		Namespace(r.namespace).Get(ctx, name, v1.GetOptions{})
	if err != nil {
		return 0, false
	}
	return claimRequest(pvc.Object)
}

// notGrownMessage says why a disk grown in the database is not grown, where disks cannot grow.
const notGrownMessage = "the storage class does not let disks grow"

// rootDiskGrowthWhereDisksGrow says, where disks cannot grow, why a root disk the database grew is not grown.
func (r *StatusReader) rootDiskGrowthWhereDisksGrow(ctx context.Context, detail *domain.VirtualMachineDetail) {
	if !detail.RootDiskGrowing {
		return
	}
	if ok, err := r.VolumeGrowthSupported(ctx); !ok && err == nil {
		detail.RootDiskGrowMessage = notGrownMessage
	}
}
