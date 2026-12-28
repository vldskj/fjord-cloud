package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) GrowVolume(_ context.Context, projectID string, id string, sizeBytes int64) (domain.Volume, error) {
	i := s.findVolume(projectID, id)
	if i < 0 {
		return domain.Volume{}, storepkg.ErrVolumeNotFound
	}
	switch {
	case s.quotaErr != nil:
		return domain.Volume{}, s.quotaErr
	case s.volumes[i].RevertingTo != "":
		return domain.Volume{}, storepkg.ErrVolumeReverting
	case sizeBytes <= s.volumes[i].SizeBytes:
		return domain.Volume{}, storepkg.ErrVolumeNotLarger
	}
	s.volumes[i].SizeBytes = sizeBytes
	return s.volumes[i], nil
}

func (s *fakeCatalogStore) VMMoving(context.Context, string) (bool, bool, error) {
	return false, false, nil
}

func (s *fakeCatalogStore) ListAllVolumes(context.Context) ([]domain.Volume, error) {
	return append([]domain.Volume{}, s.volumes...), nil
}

func (p *recordingProvisioner) GrowVolumeDisks(_ context.Context, volumes []domain.Volume, _ func(context.Context, domain.Volume) (domain.Volume, error)) error {
	for _, v := range volumes {
		p.grown = append(p.grown, v)
	}
	return p.growErr
}

// fakeGrowth says whether disks may grow; it does not know how large they are.
type fakeGrowth bool

func (f fakeGrowth) VolumeGrowthSupported(context.Context) (bool, error) { return bool(f), nil }

func (fakeGrowth) VolumeDiskBytes(context.Context, domain.Volume) (int64, bool) { return 0, false }

func (fakeGrowth) RootDiskBytes(context.Context, domain.VirtualMachine) (int64, bool) {
	return 0, false
}

// sizedDisks lets disks grow and knows how large each is, by volume or VM ID.
type sizedDisks map[string]int64

func (sizedDisks) VolumeGrowthSupported(context.Context) (bool, error) { return true, nil }

func (d sizedDisks) VolumeDiskBytes(_ context.Context, v domain.Volume) (int64, bool) {
	size, ok := d[v.ID]
	return size, ok
}

func (d sizedDisks) RootDiskBytes(_ context.Context, vm domain.VirtualMachine) (int64, bool) {
	size, ok := d[vm.ID]
	return size, ok
}

func newGrowthEnv(supported bool) (*volumeEnv, string) {
	e := newVolumeEnv()
	e.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", SizeBytes: 20 << 30}}
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: e.states,
		VolumeGrowth: fakeGrowth(supported)})
	return e, "/volumes/platform-data/grow"
}

// A volume grows when the storage class lets disks grow: the database takes the size, then the cluster is asked for
// it. A cluster that does not answer leaves the volume grown in the database, for the loop to ask again.
func TestGrowVolume(t *testing.T) {
	e, grow := newGrowthEnv(true)
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":40}`); code != http.StatusAccepted || body["data"].(map[string]any)["sizeBytes"] != float64(40<<30) {
		t.Fatalf("grow: %d %v", code, body)
	}
	if e.store.volumes[0].SizeBytes != 40<<30 || len(e.prov.grown) != 1 || e.prov.grown[0].SizeBytes != 40<<30 {
		t.Fatalf("store %d, cluster asked %v", e.store.volumes[0].SizeBytes, e.prov.grown)
	}
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	e.prov.growErr = errors.New("cluster down")
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":50}`); code != http.StatusAccepted || e.store.volumes[0].SizeBytes != 50<<30 {
		t.Fatalf("grow while the cluster fails: %d %v", code, body)
	}
}

// What cannot grow is refused before anything changes.
func TestGrowVolumeRefusals(t *testing.T) {
	cases := []struct {
		name      string
		supported bool
		state     kubevirt.VolumeState
		body      string
		code      int
		errCode   string
	}{
		{"storage class does not let disks grow", false, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE"},
		{"not larger", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":20}`, http.StatusBadRequest, "VOLUME_SIZE_NOT_LARGER"},
		{"too large", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":2000}`, http.StatusBadRequest, "VOLUME_SIZE_OUT_OF_RANGE"},
		{"no size", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{}`, http.StatusBadRequest, "VOLUME_SIZE_NOT_LARGER"},
		{"still growing", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, Growing: true}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_GROWING"},
		{"being made", true, kubevirt.VolumeState{Status: kubevirt.VolumeCreating}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
		{"being reverted", true, kubevirt.VolumeState{Status: kubevirt.VolumeReverting}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
		{"detaching", true, kubevirt.VolumeState{Status: kubevirt.VolumeDetaching}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
	}
	for _, c := range cases {
		e, grow := newGrowthEnv(c.supported)
		e.states["platform-data"] = c.state
		if code, body := e.do(t, http.MethodPost, grow, c.body); code != c.code || errCode(body) != c.errCode {
			t.Errorf("%s: %d %v", c.name, code, body)
		}
		if e.store.volumes[0].SizeBytes != 20<<30 || len(e.prov.grown) != 0 {
			t.Errorf("%s: grew to %d, asked %v", c.name, e.store.volumes[0].SizeBytes, e.prov.grown)
		}
	}
	e, grow := newGrowthEnv(true)
	e.store.quotaErr = &storepkg.QuotaError{Exceeded: []domain.QuotaExcess{{Resource: "diskBytes", Requested: 20 << 30, Limit: 30 << 30}}}
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":40}`); code != http.StatusConflict || errCode(body) != "QUOTA_EXCEEDED" || len(e.prov.grown) != 0 {
		t.Fatalf("over the limit: %d %v", code, body)
	}
}

// unreadGrowth cannot tell whether disks grow: the cluster did not answer.
type unreadGrowth struct{ fakeGrowth }

func (unreadGrowth) VolumeGrowthSupported(context.Context) (bool, error) {
	return false, errors.New("the cluster did not answer")
}

// slowGrowth answers only when given up on, or after five seconds.
type slowGrowth struct{ fakeGrowth }

func (slowGrowth) VolumeGrowthSupported(ctx context.Context) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(5 * time.Second):
		return true, nil
	}
}

// When whether disks grow cannot be read, a grow is refused as something to try again, not as storage that cannot.
func TestGrowWhenGrowthCannotBeRead(t *testing.T) {
	e, grow := newGrowthEnv(true)
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: e.states,
		VolumeGrowth: unreadGrowth{}})
	for _, path := range []string{grow, "/vms/platform-web/grow-root-disk"} {
		if code, body := e.do(t, http.MethodPost, path, `{"sizeGiB":40}`); code != http.StatusServiceUnavailable || errCode(body) != "VOLUME_GROWTH_UNKNOWN" {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}
}

// /health waits for whether disks grow no longer than for any other state of the cluster.
func TestHealthWaitsForGrowthNoLongerThanForStates(t *testing.T) {
	defer func(d time.Duration) { statusReadTimeout = d }(statusReadTimeout)
	statusReadTimeout = 50 * time.Millisecond
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: &fakeCatalogStore{}, VolumeGrowth: slowGrowth{}})
	start := time.Now()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("health waited %v for the cluster: %d %s", took, rec.Code, rec.Body.String())
	}
}

// A row read again before its disk grows is gone only when the store says it is not found; then its claim is left.
func TestARowReadAgainIsGoneOnlyWhenNotFound(t *testing.T) {
	store := &fakeCatalogStore{}
	if _, err := currentVolume(store)(context.Background(), domain.Volume{ProjectID: "platform", ID: "none"}); !errors.Is(err, kubevirt.ErrRowGone) {
		t.Errorf("volume: %v", err)
	}
	if _, err := currentVM(store)(context.Background(), domain.VirtualMachine{ProjectID: "platform", ID: "none"}); !errors.Is(err, kubevirt.ErrRowGone) {
		t.Errorf("vm: %v", err)
	}
}

// A growing volume says so, with what the cluster says against it.
func TestAGrowingVolumeSaysSo(t *testing.T) {
	e, _ := newGrowthEnv(true)
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse, Growing: true, GrowMessage: "no room"}
	code, body := e.do(t, http.MethodGet, "/volumes/platform-data", "")
	v := body["data"].(map[string]any)
	if code != http.StatusOK || v["growing"] != true || v["growMessage"] != "no room" || v["status"] != "InUse" {
		t.Fatalf("%d %v", code, body)
	}
}

// The loop asks the cluster again for every volume's and root disk's size, the root disks even when the volumes fail, for a grow whose request failed or never went out.
func TestDiskGrowSyncAsksForEverySize(t *testing.T) {
	store := &fakeCatalogStore{volumes: []domain.Volume{{ID: "a", SizeBytes: 1 << 30}, {ID: "b", SizeBytes: 2 << 30}},
		vms: []domain.VirtualMachine{{ID: "web", RootDiskBytes: 30 << 30}}}
	prov := &recordingProvisioner{growErr: errors.New("cluster down")}
	NewDiskGrowSync(store, prov, fakeGrowth(true)).round(context.Background())
	if len(prov.grown) != 2 || prov.grown[1].SizeBytes != 2<<30 || len(prov.grownRoots) != 1 || prov.grownRoots[0].RootDiskBytes != 30<<30 {
		t.Fatalf("asked %v and %v", prov.grown, prov.grownRoots)
	}
}

// slowVolumes is a provisioner whose volume claims the cluster does not answer for: it holds every grow of volumes
// until its time runs out, and says whether the root disks were given time of their own.
type slowVolumes struct{ rootsHadTime chan bool }

func (p slowVolumes) GrowVolumeDisks(ctx context.Context, _ []domain.Volume, _ func(context.Context, domain.Volume) (domain.Volume, error)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p slowVolumes) GrowRootDisks(ctx context.Context, _ []domain.VirtualMachine, _ func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error {
	p.rootsHadTime <- ctx.Err() == nil
	return nil
}

// Volumes the cluster does not answer for do not take the round's whole time: the root disks get a share of their own.
func TestRootDisksGrowWhileVolumesHang(t *testing.T) {
	defer func(d time.Duration) { diskGrowRound = d }(diskGrowRound)
	diskGrowRound = 400 * time.Millisecond
	store := &fakeCatalogStore{volumes: []domain.Volume{{ID: "a", SizeBytes: 1 << 30}}, vms: []domain.VirtualMachine{{ID: "web", RootDiskBytes: 30 << 30}}}
	prov := slowVolumes{make(chan bool, 1)}
	start := time.Now()
	NewDiskGrowSync(store, prov, fakeGrowth(true)).round(context.Background())
	if took := time.Since(start); took > diskGrowRound+100*time.Millisecond {
		t.Fatalf("the round took %v, longer than %v", took, diskGrowRound)
	}
	if !<-prov.rootsHadTime {
		t.Fatal("the root disks were asked with no time left")
	}
}

// Where disks cannot grow, the loop asks for nothing: a claim asking for less than now, as after the file system
// overhead changed, stays as it is.
func TestDiskGrowSyncAsksForNothingWhereDisksCannotGrow(t *testing.T) {
	store := &fakeCatalogStore{volumes: []domain.Volume{{ID: "a", SizeBytes: 1 << 30}}, vms: []domain.VirtualMachine{{ID: "web", RootDiskBytes: 30 << 30}}}
	prov := &recordingProvisioner{}
	NewDiskGrowSync(store, prov, fakeGrowth(false)).round(context.Background())
	if len(prov.grown) != 0 || len(prov.grownRoots) != 0 {
		t.Fatalf("asked %v and %v", prov.grown, prov.grownRoots)
	}
}

func (s *fakeCatalogStore) GrowRootDisk(_ context.Context, projectID string, vmID string, sizeBytes int64) (domain.VirtualMachine, error) {
	for i, vm := range s.vms {
		if vm.ProjectID != projectID || vm.ID != vmID {
			continue
		}
		switch {
		case s.quotaErr != nil:
			return domain.VirtualMachine{}, s.quotaErr
		case sizeBytes <= vm.RootDiskBytes:
			return domain.VirtualMachine{}, storepkg.ErrVolumeNotLarger
		}
		s.vms[i].RootDiskBytes = sizeBytes
		return s.vms[i], nil
	}
	return domain.VirtualMachine{}, storepkg.ErrNotFound
}

func (s *fakeCatalogStore) ListAllVirtualMachines(context.Context) ([]domain.VirtualMachine, error) {
	return append([]domain.VirtualMachine{}, s.vms...), nil
}

func (p *recordingProvisioner) GrowRootDisks(_ context.Context, vms []domain.VirtualMachine, _ func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error {
	p.grownRoots = append(p.grownRoots, vms...)
	return p.growErr
}

type rootGrowthEnv struct {
	store  *fakeCatalogStore
	prov   *recordingProvisioner
	status fakeStatusReader
	router http.Handler
}

func newRootGrowthEnv(supported bool, detail domain.VirtualMachineDetail) *rootGrowthEnv {
	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", Name: "web", RootDiskBytes: 20 << 30, Status: "Running"}
	e := &rootGrowthEnv{store: &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}, prov: &recordingProvisioner{}}
	detail.VirtualMachine = vm
	e.status = fakeStatusReader{details: map[string]domain.VirtualMachineDetail{vm.ID: detail}}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, StatusReader: e.status,
		VolumeGrowth: fakeGrowth(supported)})
	return e
}

func (e *rootGrowthEnv) grow(body string) (int, map[string]any) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web/grow-root-disk", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

var madeRootDisk = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded", PVCPhase: "Bound"}

// A VM's root disk grows, running or not, as a volume does.
func TestGrowRootDisk(t *testing.T) {
	e := newRootGrowthEnv(true, madeRootDisk)
	if code, body := e.grow(`{"sizeGiB":30}`); code != http.StatusAccepted || body["data"].(map[string]any)["rootDiskBytes"] != float64(30<<30) {
		t.Fatalf("grow: %d %v", code, body)
	}
	if e.store.vms[0].RootDiskBytes != 30<<30 || len(e.prov.grownRoots) != 1 || e.prov.grownRoots[0].RootDiskBytes != 30<<30 {
		t.Fatalf("store %d, cluster asked %v", e.store.vms[0].RootDiskBytes, e.prov.grownRoots)
	}
}

func TestGrowRootDiskRefusals(t *testing.T) {
	growing := madeRootDisk
	growing.RootDiskGrowing = true
	importing := domain.VirtualMachineDetail{DataVolumePhase: "ImportInProgress", PVCPhase: "Bound"}
	cases := []struct {
		name      string
		supported bool
		detail    domain.VirtualMachineDetail
		vm        func(*domain.VirtualMachine)
		body      string
		code      int
		errCode   string
	}{
		{"storage class does not let disks grow", false, madeRootDisk, nil, `{"sizeGiB":30}`, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE"},
		{"not larger", true, madeRootDisk, nil, `{"sizeGiB":20}`, http.StatusBadRequest, "ROOT_DISK_NOT_LARGER"},
		{"too large", true, madeRootDisk, nil, `{"sizeGiB":2000}`, http.StatusBadRequest, "ROOT_DISK_TOO_LARGE"},
		{"still growing", true, growing, nil, `{"sizeGiB":30}`, http.StatusConflict, "ROOT_DISK_GROWING"},
		{"still being made", true, importing, nil, `{"sizeGiB":30}`, http.StatusConflict, "VM_DISK_NOT_READY"},
		{"being reverted", true, madeRootDisk, func(vm *domain.VirtualMachine) { vm.RevertingTo = "s" }, `{"sizeGiB":30}`, http.StatusConflict, "VM_REVERTING"},
		{"being deleted", true, madeRootDisk, func(vm *domain.VirtualMachine) { vm.Status = domain.VirtualMachineDeleting }, `{"sizeGiB":30}`, http.StatusConflict, "VM_DELETING"},
	}
	for _, c := range cases {
		e := newRootGrowthEnv(c.supported, c.detail)
		if c.vm != nil {
			c.vm(&e.store.vms[0])
		}
		if code, body := e.grow(c.body); code != c.code || errCode(body) != c.errCode {
			t.Errorf("%s: %d %v", c.name, code, body)
		}
		if e.store.vms[0].RootDiskBytes != 20<<30 || len(e.prov.grownRoots) != 0 {
			t.Errorf("%s: grew to %d, asked %v", c.name, e.store.vms[0].RootDiskBytes, e.prov.grownRoots)
		}
	}
}

// A disk that is at least the asked size already, as after a restore of an older database, is not taken for grown:
// the grow is refused with how large the disk is, and nothing changes. A disk as the database says grows.
func TestGrowingADiskLargerThanTheDatabaseSaysIsRefused(t *testing.T) {
	e, grow := newGrowthEnv(true)
	disks := sizedDisks{"platform-data": 40 << 30}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: e.states, VolumeGrowth: disks})
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":30}`); code != http.StatusConflict || errCode(body) != "VOLUME_DISK_LARGER" ||
		!strings.Contains(fmt.Sprint(body), "40960 MiB") || body["error"].(map[string]any)["diskBytes"] != float64(40<<30) || e.store.volumes[0].SizeBytes != 20<<30 || len(e.prov.grown) != 0 {
		t.Fatalf("%d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":41}`); code != http.StatusAccepted {
		t.Fatalf("past the disk: %d %v", code, body)
	}
	disks["platform-data"] = 41 << 30 // as made at the size the database says
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":42}`); code != http.StatusAccepted {
		t.Fatalf("a MiB is not taken for a GiB: %d %v", code, body)
	}

	root := newRootGrowthEnv(true, madeRootDisk)
	root.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: root.store, Provisioner: root.prov, StatusReader: root.status,
		VolumeGrowth: sizedDisks{"platform-web": 30 << 30}})
	if code, body := root.grow(`{"sizeGiB":30}`); code != http.StatusConflict || errCode(body) != "ROOT_DISK_LARGER" || root.store.vms[0].RootDiskBytes != 20<<30 {
		t.Fatalf("root: %d %v", code, body)
	}
}

// unreadableGrowth cannot tell whether disks may grow.
type unreadableGrowth struct{ fakeGrowth }

func (unreadableGrowth) VolumeGrowthSupported(context.Context) (bool, error) {
	return false, errors.New("storage class unreadable")
}

// While a restored database is looked at, the loop says after each round what it failed at: nothing where disks cannot
// grow, but a cluster that fails or growth settings it could not read keep the list from being complete.
func TestDiskGrowSyncReportsEachRoundWhileReadOnly(t *testing.T) {
	store := &fakeCatalogStore{volumes: []domain.Volume{{ID: "a", SizeBytes: 1 << 30}}, vms: []domain.VirtualMachine{{ID: "web", RootDiskBytes: 30 << 30}}}
	for _, c := range []struct {
		name     string
		growth   VolumeGrowthReader
		prov     *recordingProvisioner
		complete bool
	}{
		{"disks cannot grow", fakeGrowth(false), &recordingProvisioner{}, true},
		{"disks grow", fakeGrowth(true), &recordingProvisioner{}, true},
		{"the cluster fails", fakeGrowth(true), &recordingProvisioner{growErr: errors.New("cluster down")}, false},
		{"the settings cannot be read", unreadableGrowth{}, &recordingProvisioner{}, false},
	} {
		readonly.Enable("disk grow sync")
		var out bytes.Buffer
		log.SetOutput(&out)
		NewDiskGrowSync(store, c.prov, c.growth).round(context.Background())
		readonly.Summarize()
		log.SetOutput(os.Stderr)
		readonly.Disable()
		if strings.Contains(out.String(), "the list is complete") != c.complete || strings.Contains(out.String(), "has not looked yet") {
			t.Errorf("%s:\n%s", c.name, &out)
		}
	}
}
