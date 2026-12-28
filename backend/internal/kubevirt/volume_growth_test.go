package kubevirt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func cdiConfig(overheads map[string]any) map[string]any {
	return map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "CDIConfig", "metadata": map[string]any{"name": "config"},
		"status": map[string]any{"filesystemOverhead": overheads}}
}

func growClaim(name string, request, capacity string) map[string]any {
	c := map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": name, "namespace": "fjord-vms", "uid": name + "-uid"},
		"spec": map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": request}}}}
	if capacity != "" {
		c["status"] = map[string]any{"capacity": map[string]any{"storage": capacity}}
	}
	return c
}

// sameVolume and sameVM read a row again as it was.
func sameVolume(_ context.Context, v domain.Volume) (domain.Volume, error) { return v, nil }

func sameVM(_ context.Context, vm domain.VirtualMachine) (domain.VirtualMachine, error) {
	return vm, nil
}

// A volume's current disk is asked for the size the database gives it, with the room CDI leaves for the file system
// of its storage class, as CDI asked for it when it made the disk; the patch carries that size and nothing else.
func TestGrowVolumeDisksAsksForTheSizeLikeCDI(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.1", "storageClass": map[string]any{"fjord-sc": "0.06"}}),
		growClaim("platform-data-volume", "21474836480", "21474836480"),    // the old disk, 20 GiB: not this volume's any more
		growClaim("platform-data-volume-r1", "22763326669", "22763326669"), // 20 GiB with CDI's room
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	v := domain.Volume{ID: "platform-data", SizeBytes: 40 << 30, DiskGeneration: 1}
	if err := p.GrowVolumeDisks(context.Background(), []domain.Volume{v}, sameVolume); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": "platform-data-volume-r1", "namespace": "fjord-vms", "uid": "platform-data-volume-r1-uid"},
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "45526653338"}}}}}
	if !reflect.DeepEqual(applier.patchedResources, want) {
		t.Fatalf("patched %v, want %v", applier.patchedResources, want)
	}
}

// A disk that asks for as much already, or more, is left as it is: a disk is never asked for less.
func TestGrowVolumeDisksNeverAsksForLess(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06"}),
		growClaim("platform-a-volume", "22763326669", ""),
		growClaim("platform-b-volume", "100Gi", ""),
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	volumes := []domain.Volume{{ID: "platform-a", SizeBytes: 20 << 30}, {ID: "platform-b", SizeBytes: 40 << 30}, {ID: "platform-gone", SizeBytes: 40 << 30}}
	if err := p.GrowVolumeDisks(context.Background(), volumes, sameVolume); err != nil {
		t.Fatal(err)
	}
	if len(applier.patchedResources) != 0 {
		t.Fatalf("patched %v", applier.patchedResources)
	}
}

// Without CDI's room for the file system the size is not guessed: nothing is asked for.
func TestGrowVolumeDisksWithoutCDIConfigAsksForNothing(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{growClaim("platform-a-volume", "1Gi", "")}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	err := p.GrowVolumeDisks(context.Background(), []domain.Volume{{ID: "platform-a", SizeBytes: 40 << 30}}, sameVolume)
	if err == nil || !strings.Contains(err.Error(), "CDIConfig") || len(applier.patchedResources) != 0 {
		t.Fatalf("err %v, patched %v", err, applier.patchedResources)
	}
}

// A grown volume reverted to a snapshot taken before it grew gets a disk of its size now: the snapshot's data on a
// larger disk, as a volume made from that snapshot at that size would have.
func TestARevertOfAGrownVolumeKeepsItsSize(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", SizeBytes: 40 << 30, RevertDisk: 2, RevertingTo: "old"}
	dv := BuildRevertDataVolume("fjord-vms", "fjord-sc", "", v)
	storage := dv["spec"].(map[string]any)["storage"].(map[string]any)
	if got := storage["resources"].(map[string]any)["requests"].(map[string]any)["storage"]; got != "40Gi" {
		t.Fatalf("asks for %v", got)
	}
}

// A VM's current root disk is asked for the VM's root disk size as it was made: exactly, rounded up to a MiB, since
// root disks are made with the pvc API, which CDI does not add to, whatever overhead CDIConfig has (140.99: a 2Gi
// root DataVolume has a 2Gi claim). Nothing else of the claim is patched.
func TestGrowRootDisksAsksForTheirSize(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06", "storageClass": map[string]any{"fjord-sc": "0.06"}}), // not for root disks
		growClaim("platform-web-rootdisk", "20Gi", "20Gi"),
		growClaim("platform-web-rootdisk-r2", "20Gi", "20Gi"),
		growClaim("platform-db-rootdisk", "40Gi", "40Gi"),
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	vms := []domain.VirtualMachine{
		{ID: "platform-web", RootDiskBytes: 30 << 30, RootDiskGeneration: 2},
		{ID: "platform-db", RootDiskBytes: 30 << 30}, // asks for more already
		{ID: "platform-new", RootDiskBytes: 30 << 30},
	}
	if err := p.GrowRootDisks(context.Background(), vms, sameVM); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": "platform-web-rootdisk-r2", "namespace": "fjord-vms", "uid": "platform-web-rootdisk-r2-uid"},
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "32212254720"}}}}}
	if !reflect.DeepEqual(applier.patchedResources, want) {
		t.Fatalf("patched %v, want %v", applier.patchedResources, want)
	}
}

// A VM's detail says when its root disk is growing, and what the cluster says against it.
func TestTheDetailSaysWhenTheRootDiskIsGrowing(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-web", RootDiskBytes: 30 << 30}
	for _, c := range []struct {
		pvc     map[string]any
		growing bool
	}{
		{growClaim("platform-web-rootdisk", "20Gi", "20Gi"), true},
		{growClaim("platform-web-rootdisk", "30Gi", "20Gi"), true},
		{growClaim("platform-web-rootdisk", "30Gi", "30Gi"), false},
	} {
		detail := runtimeDetail(vm, nil, nil, nil, &unstructured.Unstructured{Object: c.pvc}, nil, nil)
		if detail.RootDiskGrowing != c.growing {
			t.Errorf("%v: growing %v", c.pvc["spec"], detail.RootDiskGrowing)
		}
	}
	refused := growClaim("platform-web-rootdisk", "30Gi", "20Gi")
	refused["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "ControllerResizeError", "status": "True", "message": "no room"}}
	if detail := runtimeDetail(vm, nil, nil, nil, &unstructured.Unstructured{Object: refused}, nil, nil); detail.RootDiskGrowMessage != "no room" {
		t.Fatalf("message %q", detail.RootDiskGrowMessage)
	}
}

// Where disks cannot grow, a root disk the database grew still shows as growing, and says why it does not.
func TestARootDiskThatCannotGrowSaysWhy(t *testing.T) {
	growing := domain.VirtualMachineDetail{RootDiskGrowing: true, RootDiskGrowMessage: "no room"}
	for allow, message := range map[bool]string{true: "no room", false: notGrownMessage} {
		class := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
			"metadata": map[string]any{"name": "kvirt"}, "allowVolumeExpansion": allow}}
		config := &unstructured.Unstructured{Object: cdiConfig(map[string]any{"global": "0.06"})}
		r := NewStatusReader("fjord-vms", "kvirt", dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, class, config))
		detail := growing
		r.rootDiskGrowthWhereDisksGrow(context.Background(), &detail)
		if !detail.RootDiskGrowing || detail.RootDiskGrowMessage != message {
			t.Errorf("allowed %v: %+v", allow, detail)
		}
	}
}

// stuckClaimApplier does not answer a patch of one claim until it is given up on.
type stuckClaimApplier struct {
	*recordingApplier
	stuck string
}

func (a *stuckClaimApplier) Patch(ctx context.Context, resource map[string]any) error {
	if (&unstructured.Unstructured{Object: resource}).GetName() == a.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	return a.recordingApplier.Patch(ctx, resource)
}

// A claim the cluster does not answer for holds up no other: each is asked with a time limit of its own.
func TestAStuckClaimHoldsUpNoOther(t *testing.T) {
	defer func(d time.Duration) { claimPatchTimeout = d }(claimPatchTimeout)
	claimPatchTimeout = 50 * time.Millisecond
	applier := &stuckClaimApplier{stuck: "platform-a-volume", recordingApplier: &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06"}),
		growClaim("platform-a-volume", "1Gi", ""), growClaim("platform-b-volume", "1Gi", ""), growClaim("platform-c-volume", "1Gi", ""),
	}}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	var volumes []domain.Volume
	for _, id := range []string{"platform-a", "platform-b", "platform-c"} {
		volumes = append(volumes, domain.Volume{ID: id, SizeBytes: 2 << 30})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a round's
	defer cancel()
	start := time.Now()
	err := p.GrowVolumeDisks(ctx, volumes, sameVolume)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the stuck claim held up the round for %v", took)
	}
	if err == nil || !strings.Contains(err.Error(), "platform-a") || len(applier.patchedResources) != 2 {
		t.Fatalf("err %v, patched %d", err, len(applier.patchedResources))
	}
}

// Just before a claim is asked for more, its row is read again: a VM made again under the same name, smaller, or a
// volume that went, leaves its claim as it is.
func TestGrowingReadsTheRowAgainFirst(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{growClaim("platform-web-rootdisk", "10Gi", "10Gi")}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	read := domain.VirtualMachine{ID: "platform-web", RootDiskBytes: 30 << 30, CreatedAt: time.Unix(1, 0)}
	madeAgain := func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
		return domain.VirtualMachine{ID: "platform-web", RootDiskBytes: 10 << 30, CreatedAt: time.Unix(2, 0)}, nil
	}
	gone := func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
		return domain.VirtualMachine{}, fmt.Errorf("read: %w", ErrRowGone)
	}
	for name, current := range map[string]func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error){"made again": madeAgain, "gone": gone} {
		if err := p.GrowRootDisks(context.Background(), []domain.VirtualMachine{read}, current); err != nil || len(applier.patchedResources) != 0 {
			t.Fatalf("%s: err %v, patched %v", name, err, applier.patchedResources)
		}
	}
	grownSince := func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
		now := read
		now.RootDiskBytes = 40 << 30
		return now, nil
	}
	if err := p.GrowRootDisks(context.Background(), []domain.VirtualMachine{read}, grownSince); err != nil || len(applier.patchedResources) != 1 {
		t.Fatalf("err %v, patched %v", err, applier.patchedResources)
	}
	got := applier.patchedResources[0]["spec"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["storage"]
	if got != strconv.FormatInt(40<<30, 10) {
		t.Fatalf("asked for %v, want the size read again", got)
	}
}

// A row that cannot be read again, for another reason than that it went, is an error: the claim is not taken for done.
func TestAnUnreadRowIsAnError(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{growClaim("platform-web-rootdisk", "10Gi", "10Gi")}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	read := domain.VirtualMachine{ID: "platform-web", RootDiskBytes: 30 << 30}
	unread := func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
		return domain.VirtualMachine{}, errors.New("database timeout")
	}
	err := p.GrowRootDisks(context.Background(), []domain.VirtualMachine{read}, unread)
	if err == nil || !strings.Contains(err.Error(), "database timeout") || len(applier.patchedResources) != 0 {
		t.Fatalf("err %v, patched %v", err, applier.patchedResources)
	}
}

// Claims the cluster does not answer for take turns at the front: each round starts one further on, so three stuck
// ones in front do not keep the rest from ever being asked within a round's time.
func TestStuckClaimsTakeTurnsAtTheFront(t *testing.T) {
	defer func(d time.Duration) { claimPatchTimeout = d }(claimPatchTimeout)
	claimPatchTimeout = 50 * time.Millisecond
	names := []string{"platform-a", "platform-b", "platform-c", "platform-d"}
	var existing []map[string]any
	for _, id := range names {
		existing = append(existing, growClaim(id+"-rootdisk", "1Gi", "1Gi"))
	}
	applier := &stuckClaimApplier{stuck: "platform-a-rootdisk", recordingApplier: &recordingApplier{existing: existing}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	var vms []domain.VirtualMachine
	for _, id := range names {
		vms = append(vms, domain.VirtualMachine{ID: id, RootDiskBytes: 2 << 30})
	}
	first := map[string]bool{}
	for range len(names) {
		before := len(applier.patchedResources)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond) // too short for more than one
		_ = p.GrowRootDisks(ctx, vms, sameVM)
		cancel()
		if len(applier.patchedResources) > before {
			first[(&unstructured.Unstructured{Object: applier.patchedResources[before]}).GetName()] = true
		}
	}
	if len(first) < 2 {
		t.Fatalf("every round began with the same claims: %v", first)
	}
}

// A patch names the claim's resourceVersion, so that a late one cannot land on a claim asked for more since; a conflict
// is left for the next round.
func TestAGrowNamesTheClaimsVersion(t *testing.T) {
	c := growClaim("platform-web-rootdisk", "10Gi", "10Gi")
	c["metadata"].(map[string]any)["resourceVersion"] = "42"
	applier := &recordingApplier{existing: []map[string]any{c}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	if err := p.GrowRootDisks(context.Background(), []domain.VirtualMachine{{ID: "platform-web", RootDiskBytes: 20 << 30}}, sameVM); err != nil {
		t.Fatal(err)
	}
	if len(applier.patchedResources) != 1 || (&unstructured.Unstructured{Object: applier.patchedResources[0]}).GetResourceVersion() != "42" {
		t.Fatalf("patched %v", applier.patchedResources)
	}
}

// conflict is the cluster refusing a patch of a claim that changed since it was read.
var conflict = apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumeclaims"}, "platform-web-rootdisk", errors.New("changed"))

// growWeb asks once to grow the root disk of platform-web to 20 GiB.
func growWeb(p *Provisioner) error {
	return p.GrowRootDisks(context.Background(), []domain.VirtualMachine{{ID: "platform-web", RootDiskBytes: 20 << 30}}, sameVM)
}

// A claim that changes under every grow is left to the next round twice, and the third time in a row is a failure
// that names it, so that it is logged and not left in silence.
func TestAClaimThatKeepsChangingIsAFailure(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{growClaim("platform-web-rootdisk", "10Gi", "10Gi")}, patchErr: conflict}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	for i := range 2 {
		if err := growWeb(p); err != nil {
			t.Fatalf("conflict %d: %v", i+1, err)
		}
	}
	if err := growWeb(p); err == nil || !strings.Contains(err.Error(), "root disk of platform-web") || !strings.Contains(err.Error(), "3 ") {
		t.Fatalf("third conflict in a row: %v", err)
	}
}

// The conflicts are counted again from nothing once the claim grows, or once it is not there for a round.
func TestConflictsAreCountedAgainAfterAGrowOrAGap(t *testing.T) {
	for _, between := range []string{"grown", "gone"} {
		c := growClaim("platform-web-rootdisk", "10Gi", "10Gi")
		applier := &recordingApplier{existing: []map[string]any{c}, patchErr: conflict}
		p := NewProvisioner("fjord-vms", "fjord-sc", applier)
		for range 2 {
			if err := growWeb(p); err != nil {
				t.Fatal(err)
			}
		}
		switch between {
		case "grown":
			applier.patchErr = nil
			if err := growWeb(p); err != nil {
				t.Fatal(err)
			}
			applier.patchErr = conflict
		case "gone":
			applier.existing = nil
			if err := growWeb(p); err != nil {
				t.Fatal(err)
			}
			applier.existing = []map[string]any{c}
		}
		for i := range 2 {
			if err := growWeb(p); err != nil {
				t.Fatalf("%s, then conflict %d: %v", between, i+1, err)
			}
		}
	}
}

// A count is not kept for a claim whose row went with it: a round with nothing left to grow on its side clears it,
// and a round of the other side leaves it.
func TestConflictsGoWithTheirRow(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{growClaim("platform-web-rootdisk", "10Gi", "10Gi")}, patchErr: conflict}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	if err := growWeb(p); err != nil {
		t.Fatal(err)
	}
	if err := p.GrowVolumeDisks(context.Background(), nil, sameVolume); err != nil {
		t.Fatal(err)
	}
	if len(p.conflicts[rootDiskSide]) != 1 {
		t.Fatalf("a round of volumes changed the root disks' counts: %v", p.conflicts)
	}
	if err := p.GrowRootDisks(context.Background(), nil, sameVM); err != nil {
		t.Fatal(err)
	}
	if len(p.conflicts[rootDiskSide]) != 0 {
		t.Fatalf("the count outlived the VM: %v", p.conflicts)
	}
}

// A disk larger than the database says, as after a restore of an older database, is left as it is, and said once.
func TestADiskLargerThanTheDatabaseSaysIsToldOnce(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06"}),
		growClaim("platform-a-volume", strconv.FormatInt(claimBytes(40<<30, 0.06), 10), ""),
		growClaim("platform-b-volume", strconv.FormatInt(claimBytes(20<<30, 0.06), 10), ""), // as made: not larger
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	volumes := []domain.Volume{{ID: "platform-a", SizeBytes: 20 << 30}, {ID: "platform-b", SizeBytes: 20 << 30}}
	for range 3 {
		if err := p.GrowVolumeDisks(context.Background(), volumes, sameVolume); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logged.String(), "more than the database says"); n != 1 || !strings.Contains(logged.String(), "volume platform-a") ||
		len(applier.patchedResources) != 0 {
		t.Fatalf("told %d times, patched %v:\n%s", n, applier.patchedResources, logged.String())
	}
}

// diskBytes reads back the size a claim was made for, exactly, whatever the room CDI adds: a disk made at a size is
// never taken for a larger or a smaller one.
func TestDiskBytesIsTheSizeAClaimWasMadeFor(t *testing.T) {
	for _, overhead := range []float64{0, 0.03, 0.055, 0.06, 0.1, 0.5} {
		for gib := int64(1); gib <= 1024; gib++ {
			size := gib << 30
			if got := diskBytes(claimBytes(size, overhead), overhead); got != size {
				t.Fatalf("overhead %v, %d GiB: read back %d", overhead, gib, got)
			}
			if claimBytes(size+mib, overhead) <= claimBytes(size, overhead) {
				t.Fatalf("overhead %v, %d GiB: a MiB more asks for no more", overhead, gib)
			}
		}
	}
}

// Many asking at once while the cluster is slow to answer and fails wait for one read, not one each in a line, and a
// failure is kept a little while instead of being asked again at once.
func TestGrowthSettingsAreReadOnceForManyAtOnce(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists)
	var reads atomic.Int32
	client.PrependReactor("get", "storageclasses", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads.Add(1)
		time.Sleep(100 * time.Millisecond)
		return true, nil, errors.New("the cluster does not answer")
	})
	r := NewStatusReader("fjord-vms", "kvirt", client)
	start := time.Now()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := r.VolumeGrowthSupported(context.Background()); ok || err == nil {
				t.Errorf("growable %v, err %v", ok, err)
			}
		}()
	}
	wg.Wait()
	if n, took := reads.Load(), time.Since(start); n != 1 || took > 500*time.Millisecond {
		t.Fatalf("%d reads in %v, want one", n, took)
	}
	if _, err := r.VolumeGrowthSupported(context.Background()); err == nil || reads.Load() != 1 {
		t.Fatalf("a failure just now is read again: %d reads, err %v", reads.Load(), err)
	}
}

// Volumes still show when what tells of their growth cannot be read, and say that it was not.
func TestVolumeStatesSayWhenGrowthWasNotRead(t *testing.T) {
	config := &unstructured.Unstructured{Object: cdiConfig(map[string]any{"global": "0.06"})}
	class := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
		"metadata": map[string]any{"name": "kvirt"}, "allowVolumeExpansion": true}}
	for _, fails := range []string{"", "persistentvolumeclaims", "storageclasses", "cdiconfigs"} {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), volumeLists, config, class, dvObject("data", "Succeeded"))
		client.PrependReactor("*", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
			return action.GetResource().Resource == fails, nil, errors.New("no")
		})
		states, err := NewStatusReader("fjord-vms", "kvirt", client).VolumeStates(t.Context(), []domain.Volume{{ID: "data", SizeBytes: 1 << 30}})
		if err != nil || states["data"].Status != VolumeAvailable || states["data"].GrowthUnread != (fails != "") {
			t.Errorf("without %q: %+v %v", fails, states["data"], err)
		}
	}
}
