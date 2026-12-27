package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// The fake store's volume methods follow the Postgres store's rules.

func (s *fakeCatalogStore) findVolume(projectID, id string) int {
	for i, v := range s.volumes {
		if v.ProjectID == projectID && v.ID == id {
			return i
		}
	}
	return -1
}

func (s *fakeCatalogStore) CheckProjectQuota(context.Context, string, domain.ProjectAmounts) error {
	return s.quotaErr
}

func (s *fakeCatalogStore) CheckVirtualMachineQuota(context.Context, string, domain.CreateVirtualMachineInput, []domain.CreateVolumeInput) error {
	return s.quotaErr
}

func (s *fakeCatalogStore) GetProjectUsage(context.Context, string) (domain.ProjectUsage, error) {
	return domain.ProjectUsage{Usage: domain.ProjectAmounts{"vms": 2}, Quota: domain.ProjectAmounts{"vms": 3}}, nil
}

func (s *fakeCatalogStore) CreateVolume(_ context.Context, projectID string, in domain.CreateVolumeInput) (domain.Volume, error) {
	if s.quotaErr != nil {
		return domain.Volume{}, s.quotaErr
	}
	if err := storepkg.ValidateVolumeInput(in); err != nil {
		return domain.Volume{}, err
	}
	for _, v := range s.volumes {
		if v.ProjectID == projectID && v.Name == in.Name {
			return domain.Volume{}, storepkg.ErrVolumeNameTaken
		}
	}
	v := domain.Volume{ID: projectID + "-" + in.Name + "-x", ProjectID: projectID, Name: in.Name, SizeBytes: int64(in.SizeGiB) << 30}
	s.volumes = append(s.volumes, v)
	return v, nil
}

func (s *fakeCatalogStore) ListVolumes(_ context.Context, projectID string) ([]domain.Volume, error) {
	out := []domain.Volume{}
	for _, v := range s.volumes {
		if v.ProjectID == projectID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) GetVolume(_ context.Context, projectID string, id string) (domain.Volume, error) {
	if i := s.findVolume(projectID, id); i >= 0 {
		return s.volumes[i], nil
	}
	return domain.Volume{}, storepkg.ErrVolumeNotFound
}

func (s *fakeCatalogStore) DeleteVolume(_ context.Context, projectID string, id string, clusterDelete func(domain.Volume) error) error {
	i := s.findVolume(projectID, id)
	if i < 0 {
		return storepkg.ErrVolumeNotFound
	}
	if s.volumes[i].VMID != "" {
		return storepkg.ErrVolumeAttached
	}
	if err := clusterDelete(s.volumes[i]); err != nil {
		return err
	}
	s.volumes = append(s.volumes[:i], s.volumes[i+1:]...)
	return nil
}

func (s *fakeCatalogStore) AttachVolume(_ context.Context, projectID string, volumeID string, vmID string) error {
	found := false
	for _, vm := range s.vms {
		found = found || (vm.ProjectID == projectID && vm.ID == vmID)
	}
	if !found {
		return storepkg.ErrNotFound
	}
	i := s.findVolume(projectID, volumeID)
	if i < 0 {
		return storepkg.ErrVolumeNotFound
	}
	switch s.volumes[i].VMID {
	case vmID:
		return nil
	case "":
	default:
		return storepkg.ErrVolumeOtherVM
	}
	n := 0
	for _, v := range s.volumes {
		if v.VMID == vmID {
			n++
		}
	}
	if n >= domain.MaxVolumesPerVM {
		return storepkg.ErrVolumeLimitReached
	}
	s.volumes[i].VMID = vmID
	return nil
}

func (s *fakeCatalogStore) DetachVolume(_ context.Context, projectID string, volumeID string) error {
	i := s.findVolume(projectID, volumeID)
	if i < 0 {
		return storepkg.ErrVolumeNotFound
	}
	s.volumes[i].VMID = ""
	return nil
}

type volumeCalls struct {
	created, deleted     []string
	attached, detached   []string // "vmID/volumeID"
	order                []string // "attach" and "detach", in the order the cluster saw them
	createErr, attachErr error
	detachErr            error
	// When set, AttachVolume reports on attachStarted and then waits for attachGate.
	attachStarted, attachGate chan struct{}
}

func (p *recordingProvisioner) CreateVolume(_ context.Context, v domain.Volume) error {
	p.creating()
	p.volumes.created = append(p.volumes.created, v.ID)
	return p.volumes.createErr
}

func (p *recordingProvisioner) DeleteVolume(_ context.Context, v domain.Volume) error {
	p.volumes.deleted = append(p.volumes.deleted, v.ID)
	return p.deleteErr
}

func (p *recordingProvisioner) AttachVolume(_ context.Context, vmID string, v domain.Volume) error {
	if p.volumes.attachGate != nil {
		p.volumes.attachStarted <- struct{}{}
		<-p.volumes.attachGate
	}
	p.volumes.attached = append(p.volumes.attached, vmID+"/"+v.ID)
	p.volumes.order = append(p.volumes.order, "attach")
	return p.volumes.attachErr
}

func (p *recordingProvisioner) DetachVolume(_ context.Context, vmID string, volumeID string) error {
	p.volumes.detached = append(p.volumes.detached, vmID+"/"+volumeID)
	p.volumes.order = append(p.volumes.order, "detach")
	return p.volumes.detachErr
}

type fakeVolumeStates map[string]kubevirt.VolumeState

// unreadableStates, as a key of fakeVolumeStates, makes the cluster's states unreadable.
const unreadableStates = "!unreadable"

func (f fakeVolumeStates) VolumeStates(_ context.Context, volumes []domain.Volume) (map[string]kubevirt.VolumeState, error) {
	if _, ok := f[unreadableStates]; ok {
		return nil, errors.New("cluster down")
	}
	out := map[string]kubevirt.VolumeState{}
	for _, v := range volumes {
		if st, ok := f[v.ID]; ok {
			out[v.ID] = st
		}
	}
	return out, nil
}

type volumeEnv struct {
	store  *fakeCatalogStore
	prov   *recordingProvisioner
	states fakeVolumeStates
	router http.Handler
}

func newVolumeEnv() *volumeEnv {
	e := &volumeEnv{
		store:  &fakeCatalogStore{vms: []domain.VirtualMachine{{ID: "platform-web-01", ProjectID: "platform", Name: "web-01"}}},
		prov:   &recordingProvisioner{},
		states: fakeVolumeStates{},
	}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: e.states})
	return e
}

func (e *volumeEnv) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/projects/platform"+path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func errCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

func TestVolumeRoutesHappyPath(t *testing.T) {
	e := newVolumeEnv()
	code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":20}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	id := body["data"].(map[string]any)["id"].(string)
	if len(e.prov.volumes.created) != 1 {
		t.Fatalf("cluster create calls %v", e.prov.volumes.created)
	}
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach: %d %v", code, body)
	}
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	code, body = e.do(t, http.MethodGet, "/volumes/"+id, "")
	v := body["data"].(map[string]any)
	if code != http.StatusOK || v["vmId"] != "platform-web-01" || v["status"] != "InUse" || v["devicePath"] != kubevirt.VolumeDevicePath(id) {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusConflict || errCode(body) != "VOLUME_ATTACHED" {
		t.Fatalf("delete attached: %d %v", code, body)
	}
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/detach", ""); code != http.StatusNoContent {
		t.Fatalf("detach: %d", code)
	}
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/detach", ""); code != http.StatusNoContent {
		t.Fatalf("detach again: %d", code)
	}
	if len(e.prov.volumes.detached) != 1 {
		t.Fatalf("detaching a detached volume must not touch the cluster: %v", e.prov.volumes.detached)
	}
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable} // the VMI let go of it
	if code, _ := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if len(e.prov.volumes.deleted) != 1 {
		t.Fatalf("cluster delete calls %v", e.prov.volumes.deleted)
	}
	code, body = e.do(t, http.MethodGet, "/volumes", "")
	if code != http.StatusOK || len(body["data"].([]any)) != 0 {
		t.Fatalf("list after delete: %d %v", code, body)
	}
}

func TestCreateVolumeValidatesAndRollsBack(t *testing.T) {
	e := newVolumeEnv()
	if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"Bad_Name","sizeGiB":1}`); code != http.StatusBadRequest || errCode(body) != "INVALID_VOLUME_NAME" {
		t.Fatalf("bad name: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"big","sizeGiB":2000}`); code != http.StatusBadRequest || errCode(body) != "VOLUME_SIZE_OUT_OF_RANGE" {
		t.Fatalf("too big: %d %v", code, body)
	}
	e.do(t, http.MethodPost, "/volumes", `{"name":"dup","sizeGiB":1}`)
	if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"dup","sizeGiB":1}`); code != http.StatusConflict || errCode(body) != "VOLUME_NAME_TAKEN" {
		t.Fatalf("dup: %d %v", code, body)
	}
	e.prov.volumes.createErr = errors.New("cluster down")
	if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"lost","sizeGiB":1}`); code != http.StatusBadGateway || errCode(body) != "VOLUME_PROVISION_FAILED" {
		t.Fatalf("cluster failure: %d %v", code, body)
	}
	for _, v := range e.store.volumes {
		if v.Name == "lost" {
			t.Fatal("a volume the cluster could not create must not stay in the store")
		}
	}
}

func TestAttachRefusesVolumeNotAvailable(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"busy","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	for _, st := range []string{kubevirt.VolumeCreating, kubevirt.VolumeDetaching, kubevirt.VolumeMissing, kubevirt.VolumeFailed} {
		e.states[id] = kubevirt.VolumeState{Status: st}
		if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusConflict || errCode(body) != "VOLUME_NOT_AVAILABLE" {
			t.Fatalf("%s: %d %v", st, code, body)
		}
	}
	if len(e.prov.volumes.attached) != 0 || e.store.volumes[0].VMID != "" {
		t.Fatal("a refused attach must change nothing")
	}
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-nope"}`); code != http.StatusNotFound || errCode(body) != "VM_NOT_FOUND" {
		t.Fatalf("missing vm: %d %v", code, body)
	}
}

func TestAttachRollsBackOnClusterFailure(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"flaky","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	e.prov.volumes.attachErr = errors.New("conflict storm")
	if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusBadGateway || errCode(body) != "VOLUME_ATTACH_FAILED" {
		t.Fatalf("attach: %d %v", code, body)
	}
	if e.store.volumes[0].VMID != "" {
		t.Fatal("the store must show the volume detached after a failed cluster attach")
	}
}

func TestDeleteMissingVolume(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"ghost","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeMissing}
	_, body = e.do(t, http.MethodGet, "/volumes", "")
	if body["data"].([]any)[0].(map[string]any)["status"] != "Missing" {
		t.Fatalf("list %v", body)
	}
	if code, _ := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete missing: %d", code)
	}
}

func TestCreateVMWithVolumes(t *testing.T) {
	e := newVolumeEnv()
	code, body := e.do(t, http.MethodPost, "/vms", `{"name":"db-01","imageId":"platform-cirros","machineTypeId":"small","subnetId":"test-subnet","volumes":[{"name":"db-data","sizeGiB":50},{"name":"db-wal","sizeGiB":10}]}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	plan := e.prov.plans[len(e.prov.plans)-1]
	if len(plan.Volumes) != 2 || plan.Volumes[0].VMID != "platform-db-01" {
		t.Fatalf("plan volumes %+v", plan.Volumes)
	}
	if len(e.prov.volumes.created) != 2 || len(e.store.volumes) != 2 || e.store.volumes[1].VMID != "platform-db-01" {
		t.Fatalf("created %v store %+v", e.prov.volumes.created, e.store.volumes)
	}
}

func TestCreateVMWithVolumesRollsBackOnProvisionFailure(t *testing.T) {
	e := newVolumeEnv()
	e.prov.createErr = errors.New("cluster down")
	code, _ := e.do(t, http.MethodPost, "/vms", `{"name":"db-01","imageId":"platform-cirros","machineTypeId":"small","subnetId":"test-subnet","volumes":[{"name":"db-data","sizeGiB":50}]}`)
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", code)
	}
	if len(e.store.volumes) != 0 || len(e.prov.volumes.deleted) != 1 {
		t.Fatalf("volumes left behind: store %+v, cluster deletes %v", e.store.volumes, e.prov.volumes.deleted)
	}
	e.prov.createErr = nil
	code, _ = e.do(t, http.MethodPost, "/vms", `{"name":"db-02","imageId":"missing","machineTypeId":"small","subnetId":"test-subnet","volumes":[{"name":"db2-data","sizeGiB":5}]}`)
	if code != http.StatusBadRequest || len(e.store.volumes) != 0 {
		t.Fatalf("store refusal: %d, volumes %+v", code, e.store.volumes)
	}
}

func TestCreateVMRejectsBadVolumeList(t *testing.T) {
	e := newVolumeEnv()
	nine := `[`
	for i := 0; i < 9; i++ {
		if i > 0 {
			nine += ","
		}
		nine += `{"name":"v` + string(rune('a'+i)) + `","sizeGiB":1}`
	}
	nine += `]`
	for name, vols := range map[string]string{
		"nine":     nine,
		"dup":      `[{"name":"a","sizeGiB":1},{"name":"a","sizeGiB":2}]`,
		"bad name": `[{"name":"A","sizeGiB":1}]`,
		"bad size": `[{"name":"a","sizeGiB":0}]`,
		// A new VM's volumes start blank: a snapshot source here would be dropped without a word.
		"snapshot": `[{"name":"a","sizeGiB":1,"snapshotId":"platform-snap-01-s"}]`,
	} {
		code, body := e.do(t, http.MethodPost, "/vms", `{"name":"x","imageId":"platform-cirros","machineTypeId":"small","subnetId":"test-subnet","volumes":`+vols+`}`)
		if code != http.StatusBadRequest || errCode(body) != "INVALID_VOLUME_REQUEST" {
			t.Fatalf("%s: %d %v", name, code, body)
		}
	}
	if len(e.store.volumes) != 0 || len(e.prov.plans) != 0 || len(e.store.createInputs) != 0 {
		t.Fatal("a refused request must create nothing")
	}
}

// Two tabs: a detach sent while an attach to the same VM is still writing the VM spec must wait for it, or
// the store would say detached while the VM spec still holds the volume.
func TestAttachAndDetachOnOneVMRunInOrder(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"race","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	e.prov.volumes.attachStarted = make(chan struct{}, 1)
	e.prov.volumes.attachGate = make(chan struct{})

	attachDone := make(chan int, 1)
	go func() {
		code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`)
		attachDone <- code
	}()
	<-e.prov.volumes.attachStarted
	detachDone := make(chan int, 1)
	go func() {
		code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/detach", "")
		detachDone <- code
	}()
	select {
	case code := <-detachDone:
		t.Fatalf("detach finished (%d) while the attach was still in the cluster", code)
	case <-time.After(100 * time.Millisecond):
	}
	close(e.prov.volumes.attachGate)
	if code := <-attachDone; code != http.StatusNoContent {
		t.Fatalf("attach: %d", code)
	}
	if code := <-detachDone; code != http.StatusNoContent {
		t.Fatalf("detach: %d", code)
	}
	if got := strings.Join(e.prov.volumes.order, ","); got != "attach,detach" {
		t.Fatalf("cluster saw %s", got)
	}
	if e.store.volumes[0].VMID != "" {
		t.Fatal("the volume must end detached")
	}
}

// A volume that a VM still holds or that is being reverted cannot be deleted. One that is never finished can.
func TestDeleteRefusesBusyVolume(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"busy","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	for _, st := range []string{kubevirt.VolumeInUse, kubevirt.VolumeDetaching} {
		e.states[id] = kubevirt.VolumeState{Status: st}
		if code, body := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" {
			t.Fatalf("%s: %d %v", st, code, body)
		}
	}
	if len(e.prov.volumes.deleted) != 0 {
		t.Fatal("a refused delete must not touch the cluster")
	}
	for _, st := range []string{kubevirt.VolumeFailed, kubevirt.VolumeCreating} {
		_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"`+strings.ToLower(st)+`","sizeGiB":1}`)
		id := body["data"].(map[string]any)["id"].(string)
		e.states[id] = kubevirt.VolumeState{Status: st}
		if code, _ := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusNoContent {
			t.Fatalf("delete %s volume: %d", st, code)
		}
	}
}

// A VM being deleted may still run on its volume, which comes free with the VM's record.
func TestDetachFromADeletingVMIsRefused(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":20}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach: %d %v", code, body)
	}
	if err := e.store.MarkVirtualMachineDeleting(context.Background(), "platform", "platform-web-01"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(t, http.MethodPost, "/volumes/"+id+"/detach", ""); code != http.StatusConflict || errCode(body) != "VM_DELETING" {
		t.Fatalf("detach: %d %v", code, body)
	}
	if len(e.prov.volumes.detached) != 0 {
		t.Fatalf("detached in the cluster: %v", e.prov.volumes.detached)
	}
}

// mountVolumes asks the first boot to format and mount the new volumes; it needs cloud-init, which an ISO install
// and a Windows image do not run, and new volumes to be of use.
func TestCreateVMWithVolumesToMount(t *testing.T) {
	e := newVolumeEnv()
	e.store.images = append(e.store.images, domain.Image{ID: "platform-win", ProjectID: "platform", Name: "win", OSType: "windows", Status: "Ready"})
	const vol = `"volumes":[{"name":"db-data","sizeGiB":5}]`
	for body, want := range map[string]string{
		`{"name":"w","imageId":"platform-win","machineTypeId":"small","subnetId":"test-subnet","mountVolumes":true,` + vol + `}`:      "VOLUME_MOUNT_UNSUPPORTED",
		`{"name":"i","boot":{"iso":"platform-iso"},"machineTypeId":"small","subnetId":"test-subnet","mountVolumes":true,` + vol + `}`: "VOLUME_MOUNT_UNSUPPORTED",
	} {
		if code, got := e.do(t, http.MethodPost, "/vms", body); code != http.StatusBadRequest || got["error"].(map[string]any)["code"] != want {
			t.Errorf("%s: %d %v", body, code, got)
		}
	}
	if len(e.prov.volumes.created) != 0 {
		t.Fatalf("volumes made for a refused request: %v", e.prov.volumes.created)
	}
	// Without cloudInit given, the first boot still gets user data to mount with.
	code, got := e.do(t, http.MethodPost, "/vms", `{"name":"db-01","imageId":"platform-cirros","machineTypeId":"small","subnetId":"test-subnet","mountVolumes":true,`+vol+`}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, got)
	}
	plan := e.prov.plans[len(e.prov.plans)-1]
	if !plan.MountVolumes || plan.CloudInit == nil || len(plan.Volumes) != 1 {
		t.Fatalf("plan: mount %v cloud-init %v volumes %d", plan.MountVolumes, plan.CloudInit, len(plan.Volumes))
	}
}

// An attach the cluster answers with an error may still have changed the VM. The volume is taken out of the VM
// again, and only once that worked is it recorded as not attached; otherwise it stays attached, so that no other
// VM gets it as well.
func TestFailedAttachIsUndoneInTheVMFirst(t *testing.T) {
	for _, c := range []struct {
		name      string
		detachErr error
		attached  string
	}{
		{"undone", nil, ""},
		{"not undone", errors.New("cluster down"), "platform-web-01"},
	} {
		e := newVolumeEnv()
		_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":1}`)
		id := body["data"].(map[string]any)["id"].(string)
		e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
		e.prov.volumes.attachErr, e.prov.volumes.detachErr = errors.New("answered late"), c.detachErr
		if code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusBadGateway {
			t.Errorf("%s: attach %d", c.name, code)
		}
		// And a new volume made to go on the VM at once.
		if code, _ := e.do(t, http.MethodPost, "/volumes", `{"name":"data-02","sizeGiB":1,"vmId":"platform-web-01"}`); code != http.StatusBadGateway {
			t.Errorf("%s: create attached %d", c.name, code)
		}
		if len(e.prov.volumes.detached) != 2 || e.store.volumes[0].VMID != c.attached || e.store.volumes[1].VMID != c.attached {
			t.Errorf("%s: detached %v, recorded on %q and %q, want %q", c.name, e.prov.volumes.detached, e.store.volumes[0].VMID, e.store.volumes[1].VMID, c.attached)
		}
	}
}

// When the cluster cannot say what state a volume is in, a request to change it is refused rather than taken for
// one on an available volume; reading the list goes on as before.
func TestVolumeChangesWaitForTheClusterToAnswer(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	snap := e.snapshot(t, "s1", vol)
	e.snaps.states[snap] = kubevirt.SnapshotState{Status: kubevirt.SnapshotReady}
	e.states[unreadableStates] = kubevirt.VolumeState{}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/volumes/" + vol + "/attach", `{"vmId":"platform-web-01"}`},
		{http.MethodPost, "/snapshots", `{"name":"s2","volumeId":"` + vol + `"}`},
		{http.MethodPost, "/volumes/" + vol + "/revert", `{"snapshotId":"` + snap + `"}`},
		{http.MethodDelete, "/volumes/" + vol, ""},
	} {
		if code, body := e.do(t, c.method, c.path, c.body); code != http.StatusServiceUnavailable || errCode(body) != "VOLUME_STATE_UNAVAILABLE" {
			t.Errorf("%s %s: %d %v", c.method, c.path, code, body)
		}
	}
	if len(e.prov.volumes.attached)+len(e.prov.volumes.deleted)+len(e.prov.reverts.created) != 0 || len(e.store.volumes) != 1 {
		t.Errorf("changed: %+v %+v, %d volumes", e.prov.volumes, e.prov.reverts, len(e.store.volumes))
	}
	if code, _ := e.do(t, http.MethodGet, "/volumes", ""); code != http.StatusOK {
		t.Errorf("list: %d", code)
	}
}

// A volume recorded on a VM may be missing from the VM itself, as after a failed undo. Attaching it to that VM again
// puts it in the VM again; the cluster leaves a volume it has as it is.
func TestAttachingAgainPutsTheVolumeInTheVM(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.store.volumes[0].VMID = "platform-web-01"
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach again: %d", code)
	}
	if want := []string{"platform-web-01/" + id}; !reflect.DeepEqual(e.prov.volumes.attached, want) {
		t.Fatalf("attached %v, want %v", e.prov.volumes.attached, want)
	}
	e.prov.volumes.attachErr = errors.New("cluster down")
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+id+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusBadGateway || e.store.volumes[0].VMID != "platform-web-01" {
		t.Fatalf("attach again failing: %d, recorded on %q", code, e.store.volumes[0].VMID)
	}
}

// A delete names the disks the database does not know once, when it starts, and leaves them.
func TestDeletesNameTheDisksTheDatabaseDoesNotKnow(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodDelete, "/volumes/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete volume: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodDelete, "/vms/platform-web-01", ""); code >= 300 {
		t.Fatalf("delete vm: %d %v", code, body)
	}
	if want := []string{"volume " + id, "vm platform-web-01"}; !reflect.DeepEqual(e.prov.unknownAsked, want) {
		t.Errorf("asked %v, want %v", e.prov.unknownAsked, want)
	}
}

// After a restored backup a volume the database records as detached, on a disk that is gone, can still be in a VM,
// running or stopped. Deleting it is refused, saying which VM, and nothing is deleted.
func TestAVolumeAVMStillUsesIsNotDeleted(t *testing.T) {
	e := newVolumeEnv()
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"data-01","sizeGiB":1}`)
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeDetaching, Message: "virtual machine platform-db still has it"}
	code, body := e.do(t, http.MethodDelete, "/volumes/"+id, "")
	if code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" || !strings.Contains(body["error"].(map[string]any)["message"].(string), "platform-db") {
		t.Errorf("delete: %d %v", code, body)
	}
	if len(e.prov.volumes.deleted) != 0 || len(e.store.volumes) != 1 {
		t.Errorf("deleted %v", e.prov.volumes.deleted)
	}
}

// stuckVolumeStates is a cluster that does not answer: it returns only once it is given up on.
type stuckVolumeStates struct{}

func (stuckVolumeStates) VolumeStates(ctx context.Context, _ []domain.Volume) (map[string]kubevirt.VolumeState, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A cluster that does not answer costs the volume lists their states, not the lists: they answer within the time
// a status read may take, with what the database says and that the state was not read. A request that changes a
// volume still needs its state, and is refused.
func TestVolumeListsAnswerWhenTheClusterDoesNot(t *testing.T) {
	defer func(d time.Duration) { statusReadTimeout = d }(statusReadTimeout)
	statusReadTimeout = 100 * time.Millisecond
	defer func(d time.Duration) { stateToChangeTimeout = d }(stateToChangeTimeout)
	stateToChangeTimeout = 200 * time.Millisecond
	e := newVolumeEnv()
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: stuckVolumeStates{}})
	e.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", SizeBytes: 1 << 30, VMID: "platform-web-01"},
		{ID: "platform-free", ProjectID: "platform", Name: "free", SizeBytes: 1 << 30}}
	for _, path := range []string{"/volumes", "/volumes/platform-data"} {
		start := time.Now()
		code, body := e.do(t, http.MethodGet, path, "")
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("%s took %v", path, took)
		}
		data := body["data"]
		if list, ok := data.([]any); ok {
			data = list[0]
		}
		v, _ := data.(map[string]any)
		if code != http.StatusOK || v["status"] != kubevirt.VolumeInUse || v["stateUnread"] != true {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/volumes/platform-free/attach", `{"vmId":"platform-web-01"}`},
		{http.MethodDelete, "/volumes/platform-free", ""},
	} {
		start := time.Now()
		code, body := e.do(t, c.method, c.path, c.body)
		if took := time.Since(start); took > 2*time.Second || code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with the state unread: %d %v after %v", c.method, c.path, code, body, took)
		}
	}
}
