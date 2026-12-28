package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// fakeMediaDrives is what recordingProvisioner does with VMs' CD-ROM drives.
type fakeMediaDrives struct {
	noDrive     map[string]bool // VMs made before the drive
	driveErr    error
	inserted    []string // "vm gen image"
	insertErr   error
	ejected     []string
	ejectErr    error
	deleted     []string       // "vm gen"
	deleteCalls []string       // the VM of each call, which lists the namespace once
	hang        chan struct{}  // when set, deleting a copy waits for it to close, or for its context
	holds       map[string]int // the copy each VM's drive holds
	// insertLands has an insert that fails change the drive all the same, as when the cluster's answer is lost;
	// readErrAfterInsert is what reading the drive gives once an insert was tried.
	insertLands        bool
	readErrAfterInsert error
	tried              bool
	// duringInsert and duringEject run as the cluster is asked to insert or eject, before it answers.
	duringInsert func()
	duringEject  func()
	// onDelete runs for each copy deleted.
	onDelete func(vmID string, generation int)
}

func (p *recordingProvisioner) MediaDrive(ctx context.Context, vm domain.VirtualMachine) (bool, int, error) {
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	if p.media.tried && p.media.readErrAfterInsert != nil {
		return false, 0, p.media.readErrAfterInsert
	}
	return !p.media.noDrive[vm.ID], p.media.holds[vm.ID], p.media.driveErr
}

func (p *recordingProvisioner) InsertMedia(_ context.Context, vm domain.VirtualMachine, iso domain.Image, generation int) error {
	p.media.tried = true
	if p.media.duringInsert != nil {
		p.media.duringInsert()
	}
	if p.media.holds == nil {
		p.media.holds = map[string]int{}
	}
	if p.media.insertErr != nil {
		if p.media.insertLands {
			p.media.holds[vm.ID] = generation
		}
		return p.media.insertErr
	}
	p.media.holds[vm.ID] = generation
	p.media.inserted = append(p.media.inserted, fmt.Sprintf("%s %d %s", vm.ID, generation, iso.ID))
	delete(p.media.noDrive, vm.ID)
	return nil
}

func (p *recordingProvisioner) EjectMedia(_ context.Context, vm domain.VirtualMachine) error {
	if p.media.duringEject != nil {
		p.media.duringEject()
	}
	if p.media.ejectErr != nil {
		return p.media.ejectErr
	}
	delete(p.media.holds, vm.ID)
	p.media.ejected = append(p.media.ejected, vm.ID)
	return nil
}

func (p *recordingProvisioner) DeleteMedia(ctx context.Context, vm domain.VirtualMachine, generations []int) error {
	if p.media.hang != nil {
		select {
		case <-p.media.hang:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.media.deleteCalls = append(p.media.deleteCalls, vm.ID)
	for _, generation := range generations {
		p.media.deleted = append(p.media.deleted, fmt.Sprintf("%s %d", vm.ID, generation))
		if p.media.onDelete != nil {
			p.media.onDelete(vm.ID, generation)
		}
	}
	return nil
}

func (s *fakeCatalogStore) InsertMedia(_ context.Context, projectID, vmID, imageID string) (storepkg.MediaInsert, error) {
	if s.mediaErr != nil {
		return storepkg.MediaInsert{}, s.mediaErr
	}
	i := s.findVM(projectID, vmID)
	if i < 0 {
		return storepkg.MediaInsert{}, storepkg.ErrNotFound
	}
	j := slices.IndexFunc(s.images, func(image domain.Image) bool {
		return image.ID == imageID && (image.ProjectID == projectID || image.Scope == "public")
	})
	if j < 0 {
		return storepkg.MediaInsert{}, storepkg.ErrImageNotFound
	}
	image := s.images[j]
	if image.Format != domain.ImageFormatISO {
		return storepkg.MediaInsert{}, storepkg.ErrImageNotISO
	}
	if image.Status != "Ready" {
		return storepkg.MediaInsert{}, storepkg.ErrImageNotReady
	}
	in := storepkg.MediaInsert{Before: s.vms[i], Image: image, Generation: s.vms[i].MediaNewest + 1}
	s.vms[i].MediaImageID, s.vms[i].MediaGeneration, s.vms[i].MediaNewest = imageID, in.Generation, in.Generation
	return in, nil
}

func (s *fakeCatalogStore) UndoMediaInsert(ctx context.Context, projectID, vmID string, in storepkg.MediaInsert, inTheWay bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	i := s.findVM(projectID, vmID)
	if i < 0 {
		return nil
	}
	if s.vms[i].MediaGeneration == in.Generation && s.vms[i].MediaImageID != "" {
		s.vms[i].MediaImageID, s.vms[i].MediaGeneration = in.Before.MediaImageID, in.Before.MediaGeneration
	}
	if inTheWay {
		s.vms[i].MediaLeft = append(s.vms[i].MediaLeft, in.Generation)
	}
	return nil
}

func (s *fakeCatalogStore) MarkMediaCleared(_ context.Context, read domain.VirtualMachine) error {
	i := s.findVM(read.ProjectID, read.ID)
	if i >= 0 && s.vms[i].MediaNewest == read.MediaNewest && s.vms[i].MediaImageID == read.MediaImageID && s.vms[i].MediaGeneration == read.MediaGeneration {
		s.vms[i].MediaCleared = read.MediaClearable()
	}
	return nil
}

func (s *fakeCatalogStore) EjectMedia(ctx context.Context, projectID, vmID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	i := s.findVM(projectID, vmID)
	if i < 0 {
		return storepkg.ErrNotFound
	}
	s.vms[i].MediaImageID = ""
	return nil
}

func (f *fakeSnapshotReader) MediaStates(_ context.Context, vms []domain.VirtualMachine) (map[string]kubevirt.MediaState, error) {
	if f.mediaErr != nil {
		return nil, f.mediaErr
	}
	out := map[string]kubevirt.MediaState{}
	for _, vm := range vms {
		st, ok := f.media[vm.ID]
		if copies, known := f.copies[vm.ID]; known {
			st, ok = kubevirt.MediaState{Drive: true, Status: kubevirt.MediaEmpty, Cleared: true}, true
			if vm.MediaImageID != "" {
				st.Status = kubevirt.MediaInserted
			}
			for _, generation := range copies {
				if generation <= vm.MediaCleared || generation > vm.MediaNewest || vm.MediaImageID != "" && generation == vm.MediaGeneration {
					continue
				}
				if f.holds != nil && generation == f.holds(vm.ID) {
					st.Held, st.Cleared = append(st.Held, generation), false
					continue
				}
				st.Stale, st.Cleared = append(st.Stale, generation), false
			}
		}
		if !ok {
			st = kubevirt.MediaState{Drive: true, Status: kubevirt.MediaEmpty}
		}
		out[vm.ID] = st
	}
	return out, nil
}

// mediaEnv has the snapshot env's running VM and three images: a ready ISO of the project, a public one, and a disk.
func mediaEnv() *snapEnv {
	e := newSnapEnv()
	e.store.images = append(e.store.images,
		domain.Image{ID: "platform-tools", ProjectID: "platform", Name: "tools", Format: domain.ImageFormatISO, Status: "Ready"},
		domain.Image{ID: "public-virtio", Name: "virtio", Scope: "public", Format: domain.ImageFormatISO, Status: "Ready"},
		domain.Image{ID: "platform-disk", ProjectID: "platform", Name: "disk", Format: domain.ImageFormatDisk, Status: "Ready"},
		domain.Image{ID: "platform-pending", ProjectID: "platform", Name: "pending", Format: domain.ImageFormatISO, Status: "Importing"},
	)
	return e
}

func (e *snapEnv) media() domain.VirtualMachine {
	return e.store.vms[e.store.findVM("platform", testVM)]
}

// An ISO goes into a running VM's drive: recorded with a new copy number first, then copied and put in.
func TestInsertISOIntoARunningVM(t *testing.T) {
	e := mediaEnv()
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
		t.Fatalf("insert: %d %v", code, body)
	}
	if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 {
		t.Fatalf("recorded %+v", vm)
	}
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"public-virtio"}`); code != http.StatusAccepted {
		t.Fatalf("swap: %d %v", code, body)
	}
	if want := []string{testVM + " 1 platform-tools", testVM + " 2 public-virtio"}; !slices.Equal(e.prov.media.inserted, want) {
		t.Fatalf("inserted %v", e.prov.media.inserted)
	}
}

// A running VM made before the drive cannot take an ISO until it is stopped: adding the drive takes a restart.
func TestInsertISOWantsAStoppedVMWithoutTheDrive(t *testing.T) {
	e := mediaEnv()
	e.prov.media.noDrive = map[string]bool{testVM: true}
	code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`)
	if code != http.StatusConflict || errCode(body) != "CDROM_DRIVE_MISSING" {
		t.Fatalf("running without a drive: %d %v", code, body)
	}
	if len(e.prov.media.inserted) != 0 || e.media().MediaNewest != 0 {
		t.Fatalf("something was made: %v %+v", e.prov.media.inserted, e.media())
	}
	e.snaps.halted[testVM] = true
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
		t.Fatalf("stopped without a drive: %d %v", code, body)
	}
}

// What cannot go in is refused, and nothing is made.
func TestInsertISORefusals(t *testing.T) {
	for _, c := range []struct {
		image, code string
		status      int
		storeErr    error
	}{
		{"platform-disk", "IMAGE_NOT_ISO", http.StatusBadRequest, nil},
		{"platform-pending", "IMAGE_NOT_READY", http.StatusConflict, nil},
		{"nope", "IMAGE_NOT_FOUND", http.StatusNotFound, nil},
		{"", "INVALID_IMAGE", http.StatusBadRequest, nil},
		{"platform-tools", "IMAGE_DELETING", http.StatusConflict, storepkg.ErrImageDeleting},
		{"platform-tools", "QUOTA_EXCEEDED", http.StatusConflict, &storepkg.QuotaError{Exceeded: []domain.QuotaExcess{{Resource: domain.QuotaDiskBytes}}}},
	} {
		e := mediaEnv()
		e.store.mediaErr = c.storeErr
		code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"`+c.image+`"}`)
		if code != c.status || errCode(body) != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.image, code, body, c.status, c.code)
		}
		if len(e.prov.media.inserted) != 0 {
			t.Errorf("%s: inserted %v", c.image, e.prov.media.inserted)
		}
	}
	e := mediaEnv()
	e.store.vms[0].Status = domain.VirtualMachineDeleting
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusConflict || errCode(body) != "VM_DELETING" {
		t.Fatalf("deleting VM: %d %v", code, body)
	}
}

// A copy the cluster could not make leaves the drive as it was; one of its name already there is told apart.
func TestInsertISOThatFailsPutsTheDriveBack(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{errors.New("cluster down"), http.StatusBadGateway, "CDROM_INSERT_FAILED"},
		{kubevirt.ErrMadeElsewhere, http.StatusConflict, "CDROM_DISK_IN_THE_WAY"},
	} {
		e := mediaEnv()
		if code, _ := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
			t.Fatal(code)
		}
		e.prov.media.insertErr = c.err
		code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"public-virtio"}`)
		if code != c.status || errCode(body) != c.code {
			t.Fatalf("%v: %d %v", c.err, code, body)
		}
		if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 || vm.MediaNewest != 2 {
			t.Fatalf("%v: drive %+v", c.err, vm)
		}
		if left := e.media().MediaLeft; (c.code == "CDROM_DISK_IN_THE_WAY") != slices.Equal(left, []int{2}) {
			t.Fatalf("%v: left apart %v", c.err, left)
		}
	}
}

// An insert that fails as the time for the change runs out is still put back: the drive does not stay recorded with a
// copy that is not in it, whether the cluster failed or a disk was in the way.
func TestAnInsertThatRanOutOfTimeIsPutBack(t *testing.T) {
	old := mediaChangeTimeout
	mediaChangeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { mediaChangeTimeout = old })
	for _, err := range []error{errors.New("cluster down"), kubevirt.ErrMadeElsewhere} {
		e := mediaEnv()
		mediaCopies(e)
		if code, _ := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
			t.Fatal(code)
		}
		e.prov.media.insertErr = err
		e.prov.media.duringInsert = func() { time.Sleep(2 * mediaChangeTimeout) }
		if code, body := e.putISO(t, "public-virtio"); code < 400 {
			t.Fatalf("%v: %d %v", err, code, body)
		}
		if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 {
			t.Fatalf("%v: not put back: %+v", err, vm)
		}
	}
}

// An eject whose time ran out in the cluster is still recorded once the cluster has taken the ISO out.
func TestAnEjectThatRanOutOfTimeIsRecorded(t *testing.T) {
	old := mediaChangeTimeout
	mediaChangeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { mediaChangeTimeout = old })
	e := mediaEnv()
	mediaCopies(e)
	if code, _ := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.prov.media.duringEject = func() { time.Sleep(2 * mediaChangeTimeout) }
	if code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusAccepted {
		t.Fatalf("eject: %d %v", code, body)
	}
	if vm := e.media(); vm.MediaImageID != "" {
		t.Fatalf("the eject was not recorded: %+v", vm)
	}
}

// An insert whose answer was lost after the cluster took it is not put back: the drive is read first.
func TestAnInsertThatLandedIsKept(t *testing.T) {
	e := mediaEnv()
	e.prov.media.insertErr, e.prov.media.insertLands = errors.New("connection reset"), true
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
		t.Fatalf("insert: %d %v", code, body)
	}
	if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 {
		t.Fatalf("drive %+v", vm)
	}
}

// When the drive cannot be read after a failed insert, the ISO stays recorded: it can be taken out, and a wrong
// "empty" would hide the copy the VM may have.
func TestAnInsertNotKnownToHaveFailedStaysRecorded(t *testing.T) {
	e := mediaEnv()
	e.prov.media.insertErr, e.prov.media.readErrAfterInsert = errors.New("connection reset"), errors.New("cluster down")
	if code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusBadGateway || errCode(body) != "CDROM_INSERT_FAILED" {
		t.Fatalf("insert: %d %v", code, body)
	}
	if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 {
		t.Fatalf("drive %+v", vm)
	}
}

// A drive read with no copy left but the one in it records that, so later reads look for no older copies.
func TestADriveWithNoOldCopiesIsRecordedCleared(t *testing.T) {
	e := mediaEnv()
	i := e.store.findVM("platform", testVM)
	e.store.vms[i].MediaImageID, e.store.vms[i].MediaGeneration, e.store.vms[i].MediaNewest = "platform-tools", 3, 3
	e.snaps.media = map[string]kubevirt.MediaState{testVM: {Drive: true, Status: kubevirt.MediaInserted, Cleared: true}}
	if code, _ := e.do(t, http.MethodGet, "/vms/"+testVM, ""); code != http.StatusOK {
		t.Fatal(code)
	}
	// Up to the copy below the one in the drive: that one is still there, to be found once it is taken out.
	if vm := e.media(); vm.MediaCleared != 2 {
		t.Fatalf("cleared %d", vm.MediaCleared)
	}
}

// mediaCopies has the cluster hold the copies inserts make, and lose the ones deleted.
func mediaCopies(e *snapEnv) {
	e.snaps.copies = map[string][]int{testVM: {}}
	e.snaps.holds = func(vmID string) int { return e.prov.media.holds[vmID] }
	e.prov.media.onDelete = func(vmID string, generation int) {
		e.snaps.copies[vmID] = slices.DeleteFunc(e.snaps.copies[vmID], func(g int) bool { return g == generation })
	}
}

// look reads the VM's detail, as a person opening it does.
func (e *snapEnv) look(t *testing.T) {
	t.Helper()
	if code, body := e.do(t, http.MethodGet, "/vms/"+testVM, ""); code != http.StatusOK {
		t.Fatalf("look: %d %v", code, body)
	}
}

// The copy in the drive is not recorded cleared while it is there: once taken out, the next look finds and deletes it.
func TestACopyLookedAtInTheDriveIsDeletedOnceTakenOut(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	if code, _ := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.snaps.copies[testVM] = append(e.snaps.copies[testVM], 1)
	e.look(t)
	if vm := e.media(); vm.MediaCleared != 0 {
		t.Fatalf("cleared %d with copy 1 in the drive", vm.MediaCleared)
	}
	if code, _ := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.look(t)
	if !slices.Equal(e.prov.media.deleted, []string{testVM + " 1"}) {
		t.Fatalf("deleted %v", e.prov.media.deleted)
	}
	e.look(t)
	if vm := e.media(); vm.MediaCleared != 1 || len(e.snaps.copies[testVM]) != 0 {
		t.Fatalf("cleared %d, copies %v", vm.MediaCleared, e.snaps.copies[testVM])
	}
}

// Swapping one ISO for another deletes the first copy, and the second once it is taken out.
func TestASwappedCopyAndTheLastAreBothDeleted(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	for i, image := range []string{"platform-tools", "public-virtio"} {
		if code, _ := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"`+image+`"}`); code != http.StatusAccepted {
			t.Fatal(code)
		}
		e.snaps.copies[testVM] = append(e.snaps.copies[testVM], i+1)
		e.look(t)
	}
	e.look(t)
	if vm := e.media(); !slices.Equal(e.prov.media.deleted, []string{testVM + " 1"}) || vm.MediaCleared != 1 {
		t.Fatalf("after the swap: deleted %v, cleared %d", e.prov.media.deleted, vm.MediaCleared)
	}
	if code, _ := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.look(t)
	e.look(t)
	if vm := e.media(); !slices.Equal(e.prov.media.deleted, []string{testVM + " 1", testVM + " 2"}) || vm.MediaCleared != 2 || len(e.snaps.copies[testVM]) != 0 {
		t.Fatalf("after taking it out: deleted %v, cleared %d, copies %v", e.prov.media.deleted, vm.MediaCleared, e.snaps.copies[testVM])
	}
}

// A look while an insert is under way sees the new copy in the drive; when the insert then fails, the copy it may have
// left is still found and deleted.
func TestACopyOfAFailedInsertLookedAtMeanwhileIsDeleted(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	e.prov.media.insertErr = errors.New("cluster down")
	e.prov.media.duringInsert = func() {
		e.snaps.copies[testVM] = append(e.snaps.copies[testVM], 1)
		e.look(t)
	}
	if code, _ := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusBadGateway {
		t.Fatal(code)
	}
	e.prov.media.duringInsert = nil
	if vm := e.media(); vm.MediaImageID != "" || vm.MediaCleared != 0 {
		t.Fatalf("after the failed insert %+v", vm)
	}
	e.look(t)
	e.look(t)
	if vm := e.media(); !slices.Equal(e.prov.media.deleted, []string{testVM + " 1"}) || vm.MediaCleared != 1 {
		t.Fatalf("deleted %v, cleared %d", e.prov.media.deleted, vm.MediaCleared)
	}
}

// Taking the ISO out works while the VM runs; the cluster goes first, so a failure leaves it recorded.
func TestEjectISO(t *testing.T) {
	e := mediaEnv()
	if code, _ := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"platform-tools"}`); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.prov.media.ejectErr = errors.New("cluster down")
	if code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusBadGateway || errCode(body) != "CDROM_EJECT_FAILED" {
		t.Fatalf("eject failure: %d %v", code, body)
	}
	if e.media().MediaImageID != "platform-tools" {
		t.Fatal("a failed eject was recorded")
	}
	e.prov.media.ejectErr = nil
	if code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusAccepted {
		t.Fatalf("eject: %d %v", code, body)
	}
	if e.media().MediaImageID != "" || !slices.Equal(e.prov.media.ejected, []string{testVM}) {
		t.Fatalf("after eject %+v %v", e.media(), e.prov.media.ejected)
	}
}

// Reading the VM shows its drive and deletes the old copies nothing has any more: never the one in the drive, nor one
// numbered past what the database knows.
func TestVMDetailShowsTheDriveAndDropsOldCopies(t *testing.T) {
	e := mediaEnv()
	i := e.store.findVM("platform", testVM)
	e.store.vms[i].MediaImageID, e.store.vms[i].MediaGeneration, e.store.vms[i].MediaNewest = "platform-tools", 2, 3
	e.snaps.media = map[string]kubevirt.MediaState{testVM: {Drive: true, Status: kubevirt.MediaInserting, Message: "cloning", Stale: []int{1, 2, 3, 4}}}
	code, body := e.do(t, http.MethodGet, "/vms/"+testVM, "")
	if code != http.StatusOK {
		t.Fatalf("detail: %d %v", code, body)
	}
	media, _ := body["data"].(map[string]any)["media"].(map[string]any)
	if media["imageId"] != "platform-tools" || media["status"] != kubevirt.MediaInserting || media["message"] != "cloning" || media["drive"] != true {
		t.Fatalf("media %v", media)
	}
	if want := []string{testVM + " 1", testVM + " 3"}; !slices.Equal(e.prov.media.deleted, want) {
		t.Fatalf("deleted %v, want %v", e.prov.media.deleted, want)
	}
}

// A drive whose state cannot be read deletes nothing, and the detail still answers.
func TestVMDetailWithTheDriveUnread(t *testing.T) {
	e := mediaEnv()
	e.store.vms[e.store.findVM("platform", testVM)].MediaNewest = 2
	e.snaps.mediaErr = errors.New("cluster down")
	if code, body := e.do(t, http.MethodGet, "/vms/"+testVM, ""); code != http.StatusOK {
		t.Fatalf("detail: %d %v", code, body)
	}
	if len(e.prov.media.deleted) != 0 {
		t.Fatalf("deleted %v", e.prov.media.deleted)
	}
}

// An old copy that is slow to go does not hold up the list: it is settled beside it, like a revert, and the list does
// not spend its time for reading on it.
func TestAListDoesNotWaitForAnOldCopy(t *testing.T) {
	shortSettle(t)
	e := mediaEnv()
	e.store.vms[e.store.findVM("platform", testVM)].MediaNewest = 2
	e.snaps.media = map[string]kubevirt.MediaState{testVM: {Drive: true, Status: kubevirt.MediaEmpty, Stale: []int{1}}}
	e.prov.media.hang = make(chan struct{})
	start := time.Now()
	code, body := e.do(t, http.MethodGet, "/vms", "")
	if took := time.Since(start); code != http.StatusOK || took > time.Second {
		t.Fatalf("list: %d in %v: %v", code, took, body)
	}
	close(e.prov.media.hang)
	settled(t)
	if want := []string{testVM + " 1"}; !slices.Equal(e.prov.media.deleted, want) {
		t.Fatalf("deleted %v, want %v", e.prov.media.deleted, want)
	}
}

// A look that cannot read the drives says so: what was not read was not settled.
func TestALookTellsOfDrivesItCouldNotRead(t *testing.T) {
	e := mediaEnv()
	e.snaps.mediaErr = errors.New("cluster down")
	vm := e.media()
	vm.MediaNewest = 1
	err := LookAndSettle(t.Context(), func(ctx context.Context) error {
		settleMedia(ctx, e.store, e.prov, e.snaps, &vpcLocks{}, []domain.VirtualMachine{vm})
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "cluster down") {
		t.Fatalf("look: %v", err)
	}
}

// putISO puts an ISO in the test VM's drive and has the cluster hold the copy made.
func (e *snapEnv) putISO(t *testing.T, image string) (int, map[string]any) {
	t.Helper()
	code, body := e.do(t, http.MethodPut, "/vms/"+testVM+"/cdrom", `{"imageId":"`+image+`"}`)
	if code == http.StatusAccepted {
		e.snaps.copies[testVM] = append(e.snaps.copies[testVM], e.media().MediaGeneration)
	}
	return code, body
}

// However often an ISO is swapped, with nobody looking at the VM, the old copy goes before a new one is made: the
// cluster holds at most the copy in use and the new one.
func TestRepeatedInsertsKeepAtMostTwoCopies(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	for i := range 20 {
		image := []string{"platform-tools", "public-virtio"}[i%2]
		if code, body := e.putISO(t, image); code != http.StatusAccepted {
			t.Fatalf("insert %d: %d %v", i+1, code, body)
		}
		if copies := e.snaps.copies[testVM]; len(copies) > 2 {
			t.Fatalf("after insert %d the cluster holds copies %v", i+1, copies)
		}
	}
	if len(e.prov.media.deleted) != 18 {
		t.Fatalf("deleted %v", e.prov.media.deleted)
	}
}

// With an ISO in the drive, inserts that fail again and again leave no more than the copy in use and the last one tried:
// the copies of failed inserts are numbered past the one in use, and go before the next is made. The copy in use stays.
func TestFailedInsertsBesideAnISOKeepAtMostTwoCopies(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	if code, body := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
		t.Fatalf("first insert: %d %v", code, body)
	}
	e.prov.media.insertErr = errors.New("cluster down")
	e.prov.media.duringInsert = func() { e.snaps.copies[testVM] = append(e.snaps.copies[testVM], e.media().MediaNewest) }
	for i := range 20 {
		if code, body := e.putISO(t, "public-virtio"); code != http.StatusBadGateway {
			t.Fatalf("insert %d: %d %v", i+1, code, body)
		}
		if copies := e.snaps.copies[testVM]; len(copies) > 2 || !slices.Contains(copies, 1) {
			t.Fatalf("after failed insert %d the cluster holds copies %v", i+1, copies)
		}
	}
	if slices.Contains(e.prov.media.deleted, testVM+" 1") {
		t.Fatalf("the copy in use was deleted: %v", e.prov.media.deleted)
	}
	if vm := e.media(); vm.MediaImageID != "platform-tools" || vm.MediaGeneration != 1 {
		t.Fatalf("drive %+v", vm)
	}
}

// An insert recorded as failed and put back may reach the VM after all: the VM then holds its copy, which the database
// does not have in the drive. A new ISO still goes in, in its place, and the copy left goes with the next clearing.
func TestAnInsertGoesInPastAFailedOneThatLandedLate(t *testing.T) {
	for name, first := range map[string]string{"an ISO in the drive": "platform-tools", "the drive empty": ""} {
		t.Run(name, func(t *testing.T) {
			e := mediaEnv()
			mediaCopies(e)
			if first != "" {
				if code, body := e.putISO(t, first); code != http.StatusAccepted {
					t.Fatalf("first insert: %d %v", code, body)
				}
			}
			e.prov.media.insertErr = errors.New("cluster down")
			if code, body := e.putISO(t, "public-virtio"); code != http.StatusBadGateway {
				t.Fatalf("failed insert: %d %v", code, body)
			}
			late := e.media().MediaNewest
			if vm := e.media(); vm.MediaImageID != first {
				t.Fatalf("not put back: %+v", vm)
			}
			// It lands after all.
			e.prov.media.holds[testVM] = late
			e.snaps.copies[testVM] = append(e.snaps.copies[testVM], late)
			e.prov.media.insertErr = nil
			if code, body := e.putISO(t, "public-virtio"); code != http.StatusAccepted {
				t.Fatalf("insert with copy %d left in the VM: %d %v", late, code, body)
			}
			if vm := e.media(); vm.MediaImageID != "public-virtio" || e.prov.media.holds[testVM] != vm.MediaGeneration {
				t.Fatalf("drive %+v, the VM holds %d", vm, e.prov.media.holds[testVM])
			}
			if code, body := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
				t.Fatalf("next insert: %d %v", code, body)
			}
			if copies := e.snaps.copies[testVM]; len(copies) > 2 || slices.Contains(copies, late) {
				t.Fatalf("copies %v; the one that landed late is %d", copies, late)
			}
		})
	}
}

// An old copy that does not go when deleted keeps a new ISO out until it has gone, and nothing is recorded meanwhile.
func TestAnInsertWaitsForAnOldCopyToGo(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	e.prov.media.onDelete = nil
	for _, image := range []string{"platform-tools", "public-virtio"} {
		if code, _ := e.putISO(t, image); code != http.StatusAccepted {
			t.Fatal(code)
		}
	}
	before := e.media()
	code, body := e.putISO(t, "platform-tools")
	if code != http.StatusConflict || errCode(body) != "CDROM_OLD_COPY_LEFT" {
		t.Fatalf("insert with copy 1 left: %d %v", code, body)
	}
	if after := e.media(); after.MediaNewest != before.MediaNewest || after.MediaImageID != before.MediaImageID {
		t.Fatalf("a refused insert was recorded: %+v", after)
	}
	// Once it has gone, the ISO goes in.
	e.snaps.copies[testVM] = []int{2}
	if code, body := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
		t.Fatalf("insert once copy 1 went: %d %v", code, body)
	}
}

// Old copies go with nobody looking at the VM: the loop that finishes deletes also sweeps the drives, and a round
// that cannot read the cluster leaves it to the next.
func TestOldCopiesGoWithoutALook(t *testing.T) {
	e := mediaEnv()
	mediaCopies(e)
	if code, _ := e.putISO(t, "platform-tools"); code != http.StatusAccepted {
		t.Fatal(code)
	}
	if code, _ := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdrom", ""); code != http.StatusAccepted {
		t.Fatal(code)
	}
	e.snaps.mediaErr = errors.New("cluster down")
	sweepMedia(context.Background(), e.store, e.prov, e.snaps, &vpcLocks{})
	if len(e.prov.media.deleted) != 0 {
		t.Fatalf("deleted %v with the cluster unread", e.prov.media.deleted)
	}
	e.snaps.mediaErr = nil
	sweepMedia(context.Background(), e.store, e.prov, e.snaps, &vpcLocks{})
	sweepMedia(context.Background(), e.store, e.prov, e.snaps, &vpcLocks{})
	if vm := e.media(); !slices.Equal(e.prov.media.deleted, []string{testVM + " 1"}) || vm.MediaCleared != 1 {
		t.Fatalf("deleted %v, cleared %d", e.prov.media.deleted, vm.MediaCleared)
	}
}

// A round of the sweep deletes the old copies of a few VMs only, each VM's in one go; the next round takes the rest.
func TestTheSweepTakesAFewVMsARound(t *testing.T) {
	e := mediaEnv()
	e.snaps.copies = map[string][]int{}
	e.prov.media.onDelete = func(vmID string, generation int) {
		e.snaps.copies[vmID] = slices.DeleteFunc(e.snaps.copies[vmID], func(g int) bool { return g == generation })
	}
	var ids []string
	for i := range deletesAtOnce + 2 {
		vm := domain.VirtualMachine{ID: fmt.Sprintf("platform-old-%d", i), ProjectID: "platform", MediaNewest: 2}
		e.store.vms = append(e.store.vms, vm)
		e.snaps.copies[vm.ID] = []int{1, 2}
		ids = append(ids, vm.ID)
	}
	sweepMedia(context.Background(), e.store, e.prov, e.snaps, &vpcLocks{})
	if calls := e.prov.media.deleteCalls; len(calls) != deletesAtOnce || len(e.prov.media.deleted) != 2*deletesAtOnce {
		t.Fatalf("first round: calls %v, deleted %v", calls, e.prov.media.deleted)
	}
	sweepMedia(context.Background(), e.store, e.prov, e.snaps, &vpcLocks{})
	for _, id := range ids {
		if len(e.snaps.copies[id]) != 0 {
			t.Fatalf("after two rounds %s has %v", id, e.snaps.copies[id])
		}
	}
}

func (s *fakeCatalogStore) ListVMsWithMediaCopies(context.Context) ([]domain.VirtualMachine, error) {
	var out []domain.VirtualMachine
	for _, vm := range s.vms {
		if vm.MediaToClear() {
			out = append(out, vm)
		}
	}
	return out, nil
}
