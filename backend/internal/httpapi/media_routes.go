package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// mediaChangeTimeout is how long putting an ISO in or taking it out may take; a variable for tests.
var mediaChangeTimeout = changeTimeout

func mediaChangeContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), mediaChangeTimeout)
}

// recordContext is the time to write down what the cluster did, or put back what it did not, after the change's time.
func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

// registerMediaRoutes serves a VM's own CD-ROM drive: an ISO is put in, swapped and taken out, also while the VM runs.
// Each insert copies the ISO anew; the copy it replaces goes once the VM has let it go (settleMedia, sweepMedia). An
// insert waits for the old copies to have gone first, so a drive has at most the copy in use and the new one; for a
// while three, when an insert recorded as failed and put back reached the VM late, until the next clearing.
func registerMediaRoutes(router chi.Router, store Store, provisioner Provisioner, snapshots SnapshotStateReader, moves *VMMoves, vmLocks *vpcLocks) {
	router.Put("/api/v1/projects/{projectID}/vms/{vmID}/cdrom", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ImageID string `json:"imageId"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON with known fields")
			return
		}
		if request.ImageID == "" {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE", "imageId is required")
			return
		}
		vm, unlock, ok := mediaVM(w, r, store, moves, vmLocks)
		if !ok {
			return
		}
		defer unlock()
		// The cluster may not answer: the VM's lock is not kept past the change timeout, whoever waits.
		ctx, cancel := mediaChangeContext(r)
		defer cancel()
		drive, holds, err := provisioner.MediaDrive(ctx, vm)
		if err != nil {
			log.Printf("read the drive of %s: %v", vm.ID, err)
			writeError(w, http.StatusBadGateway, "CDROM_INSERT_FAILED", "could not read the virtual machine in the cluster; try again")
			return
		}
		// A drive added to a running VM waits for a restart, and one added with its ISO is refused.
		if !drive {
			if snapshots == nil {
				writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not tell whether the virtual machine is stopped; try again")
				return
			}
			halted, err := snapshots.VirtualMachineHalted(ctx, vm.ID)
			if err != nil {
				log.Printf("read VM %s: %v", vm.ID, err)
				haltedUnknown(w, err)
				return
			}
			if !halted {
				writeError(w, http.StatusConflict, "CDROM_DRIVE_MISSING", "this virtual machine has no drive an ISO can go in while it runs; stop it and put the ISO in")
				return
			}
		}
		// Under the VM's lock, as every copy is made under it: two inserts at once do not both find the drive cleared.
		if vm.MediaToClear() && !clearOldMedia(ctx, store, provisioner, snapshots, vm, holds) {
			writeError(w, http.StatusConflict, "CDROM_OLD_COPY_LEFT", "the ISO put in before is still being cleared away; try again shortly")
			return
		}
		in, err := store.InsertMedia(ctx, vm.ProjectID, vm.ID, request.ImageID)
		if err != nil {
			if writeQuotaError(w, err) {
				return
			}
			switch {
			case errors.Is(err, storepkg.ErrImageNotFound):
				writeError(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "the image was not found")
			case errors.Is(err, storepkg.ErrImageNotISO):
				writeError(w, http.StatusBadRequest, "IMAGE_NOT_ISO", "only an ISO goes in a CD-ROM")
			case errors.Is(err, storepkg.ErrImageNotReady):
				writeError(w, http.StatusConflict, "IMAGE_NOT_READY", "image has not finished importing")
			case errors.Is(err, storepkg.ErrImageDeleting):
				writeError(w, http.StatusConflict, "IMAGE_DELETING", "the image is being deleted")
			case errors.Is(err, storepkg.ErrNotFound):
				writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			default:
				log.Printf("record ISO %s in %s: %v", request.ImageID, vm.ID, err)
				writeError(w, http.StatusInternalServerError, "CDROM_INSERT_FAILED", "failed to record the ISO")
			}
			return
		}
		auditDetail(w, "iso:"+detailName(in.Image.Name))
		if err := provisioner.InsertMedia(ctx, in.Before, in.Image, in.Generation); err != nil {
			log.Printf("insert ISO %s in %s as copy %d: %v", in.Image.ID, vm.ID, in.Generation, err)
			// Its own time: the change's may have run out, and the drive must not stay recorded with a copy not in it.
			undoCtx, cancelUndo := recordContext(ctx)
			defer cancelUndo()
			if !undoMediaInsert(undoCtx, store, provisioner, vm, in, err, w) {
				return
			}
		}
		cur, err := store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
		if err != nil {
			cur = vm
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"data": cur})
	})

	router.Delete("/api/v1/projects/{projectID}/vms/{vmID}/cdrom", func(w http.ResponseWriter, r *http.Request) {
		vm, unlock, ok := mediaVM(w, r, store, moves, vmLocks)
		if !ok {
			return
		}
		defer unlock()
		ctx, cancel := mediaChangeContext(r)
		defer cancel()
		// The cluster first: a failure leaves the ISO recorded, and doing it again finishes it.
		if err := provisioner.EjectMedia(ctx, vm); err != nil {
			log.Printf("eject the ISO of %s: %v", vm.ID, err)
			writeError(w, http.StatusBadGateway, "CDROM_EJECT_FAILED", "the cluster could not take the ISO out; try again")
			return
		}
		// Its own time, once the cluster has taken it out.
		recordCtx, cancelRecord := recordContext(ctx)
		defer cancelRecord()
		if err := store.EjectMedia(recordCtx, vm.ProjectID, vm.ID); err != nil && !errors.Is(err, storepkg.ErrNotFound) {
			log.Printf("record the eject of %s: %v", vm.ID, err)
			writeError(w, http.StatusInternalServerError, "CDROM_EJECT_FAILED", "failed to record that the ISO was taken out")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}

// undoMediaInsert puts the drive back as it was before an insert that failed, and answers the request, unless the
// cluster took the change all the same: its answer can be lost after it did. It reports whether the insert stands.
func undoMediaInsert(ctx context.Context, store Store, provisioner Provisioner, vm domain.VirtualMachine, in storepkg.MediaInsert, err error, w http.ResponseWriter) bool {
	inTheWay := errors.Is(err, kubevirt.ErrMadeElsewhere)
	if !inTheWay {
		_, holds, readErr := provisioner.MediaDrive(ctx, vm)
		if readErr != nil {
			// Not known either way: the ISO stays recorded, which shows the drive as it is and lets it be taken out.
			log.Printf("read the drive of %s after a failed insert: %v", vm.ID, readErr)
			writeError(w, http.StatusBadGateway, "CDROM_INSERT_FAILED", "the cluster could not put the ISO in; try again")
			return false
		}
		if holds == in.Generation {
			return true
		}
	}
	// The copy, if made, is not in the drive and goes as an old one; a disk in the way stays, not counted as ours.
	if undoErr := store.UndoMediaInsert(ctx, vm.ProjectID, vm.ID, in, inTheWay); undoErr != nil {
		log.Printf("put back the drive of %s: %v", vm.ID, undoErr)
	}
	if inTheWay {
		writeError(w, http.StatusConflict, "CDROM_DISK_IN_THE_WAY", diskInTheWay)
	} else {
		writeError(w, http.StatusBadGateway, "CDROM_INSERT_FAILED", "the cluster could not put the ISO in; try again")
	}
	return false
}

// mediaVM reads the VM of a drive request under its lock, refusing one being deleted, being moved,
// or made anew since it was seen.
func mediaVM(w http.ResponseWriter, r *http.Request, store Store, moves *VMMoves, vmLocks *vpcLocks) (domain.VirtualMachine, func(), bool) {
	projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
	unlock, ok := lockVM(w, r, vmLocks, projectID, vmID)
	if !ok {
		return domain.VirtualMachine{}, nil, false
	}
	vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
	if err != nil {
		unlock()
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
		return vm, nil, false
	}
	if refuseOtherVM(w, r, "createdAt", vm) || !refuseWhileVMDeleting(w, vm) || !moves.refuse(w, r, vm.ID) {
		unlock()
		return vm, nil, false
	}
	return vm, unlock, true
}

// settleMedia reads the drives of these VMs and deletes the old copies nothing has any more, reading each VM again under
// its lock, as every copy is made under it. Like a revert it goes on beside the look, which waits for it no longer than
// settleWait. It returns the states read; nil when they could not be read, which the look is told of.
func settleMedia(ctx context.Context, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, vms []domain.VirtualMachine) map[string]kubevirt.MediaState {
	return settleMediaOf(ctx, store, provisioner, reader, locks, vms, 0)
}

// settleMediaOf is settleMedia deleting the copies of at most most VMs, taken in no fixed order so ones whose copies
// stay do not keep the others waiting; 0 is all of them.
func settleMediaOf(ctx context.Context, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, vms []domain.VirtualMachine, most int) map[string]kubevirt.MediaState {
	if reader == nil || len(vms) == 0 {
		return nil
	}
	states, err := reader.MediaStates(ctx, vms)
	if err != nil {
		log.Printf("read CD-ROM drives: %v", err)
		fullLookOf(ctx).couldNotRead(fmt.Errorf("read CD-ROM drives: %w", err))
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, settleWait)
	defer cancel()
	if most > 0 {
		vms = slices.Clone(vms)
		rand.Shuffle(len(vms), func(i, j int) { vms[i], vms[j] = vms[j], vms[i] })
	}
	deleting := 0
	for _, read := range vms {
		if states[read.ID].Cleared && read.MediaCleared < read.MediaClearable() {
			if err := store.MarkMediaCleared(ctx, read); err != nil {
				log.Printf("record that %s has no old ISO copies: %v", read.ID, err)
			}
		}
		stale := states[read.ID].Stale
		if len(stale) == 0 || most > 0 && deleting >= most {
			continue
		}
		deleting++
		// Not under the VM's own name: a revert settled meanwhile would be taken for this.
		settle(wait, locks, lockName{"vm-media", read.ProjectID, read.ID}, func(ctx context.Context) (bool, error) {
			return true, removeStaleMedia(ctx, store, provisioner, locks, read, stale)
		})
	}
	return states
}

func removeStaleMedia(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, read domain.VirtualMachine, stale []int) error {
	unlock, err := locks.lock(ctx, vmLock(read.ProjectID, read.ID))
	if err != nil {
		return fmt.Errorf("wait for VM %s: %w", read.ID, err)
	}
	defer unlock()
	vm, err := store.GetVirtualMachine(ctx, read.ProjectID, read.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && !vm.CreatedAt.Equal(read.CreatedAt) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read VM %s: %w", read.ID, err)
	}
	return deleteStaleMedia(ctx, provisioner, vm, stale)
}

// deleteStaleMedia deletes these old copies of the VM's drive, read under its lock.
func deleteStaleMedia(ctx context.Context, provisioner Provisioner, vm domain.VirtualMachine, stale []int) error {
	var old []int
	for _, generation := range stale {
		// The copy in the drive, and one numbered past what the database knows, as after a restored backup, stay.
		if (vm.MediaImageID != "" && generation == vm.MediaGeneration) || generation > vm.MediaNewest {
			continue
		}
		old = append(old, generation)
	}
	if len(old) == 0 {
		return nil
	}
	if err := provisioner.DeleteMedia(ctx, vm, old); err != nil {
		return fmt.Errorf("remove VM %s's old ISO copies %v: %w", vm.ID, old, err)
	}
	return nil
}

// clearOldMedia deletes the old copies of the VM's drive, read under its lock, and says whether a new one may be made:
// read once, deleted, and read again. None left is recorded cleared, as a look would. The copy the VM holds, holds, when
// the database does not have it in the drive, may be left: an insert recorded as failed reached the VM after all, and the
// new insert takes its place, after which it is an old copy like any other.
func clearOldMedia(ctx context.Context, store Store, provisioner Provisioner, reader SnapshotStateReader, vm domain.VirtualMachine, holds int) bool {
	inUse := 0
	if vm.MediaImageID != "" {
		inUse = vm.MediaGeneration
	}
	if reader == nil {
		return false
	}
	for try := 0; ; try++ {
		states, err := reader.MediaStates(ctx, []domain.VirtualMachine{vm})
		if err != nil {
			log.Printf("read the drive of %s before an insert: %v", vm.ID, err)
			return false
		}
		st := states[vm.ID]
		if st.Cleared {
			if err := store.MarkMediaCleared(ctx, vm); err != nil {
				log.Printf("record that %s has no old ISO copies: %v", vm.ID, err)
				return false
			}
			return true
		}
		if holds != 0 && holds != inUse && len(st.Stale) == 0 && slices.Equal(st.Held, []int{holds}) {
			return true
		}
		if try > 0 {
			return false
		}
		if err := deleteStaleMedia(ctx, provisioner, vm, st.Stale); err != nil {
			log.Printf("clear the drive of %s before an insert: %v", vm.ID, err)
		}
	}
}

// mediaOf is the drive the VM detail shows; nil when it was not read.
func mediaOf(vm domain.VirtualMachine, states map[string]kubevirt.MediaState) *domain.MediaDrive {
	st, ok := states[vm.ID]
	if !ok {
		return nil
	}
	return &domain.MediaDrive{Drive: st.Drive, ImageID: vm.MediaImageID, Status: st.Status, Message: st.Message}
}

// withMediaCopies are the VMs whose drive may have copies: one is in it, or not all old ones are known gone.
func withMediaCopies(vms []domain.VirtualMachine) []domain.VirtualMachine {
	var out []domain.VirtualMachine
	for _, vm := range vms {
		if vm.MediaImageID != "" || vm.MediaNewest > vm.MediaCleared {
			out = append(out, vm)
		}
	}
	return out
}

// mediaCopyLister lists the VMs of every project whose drive may have copies.
type mediaCopyLister interface {
	ListVMsWithMediaCopies(ctx context.Context) ([]domain.VirtualMachine, error)
}

// sweepMedia clears the old copies of every VM that may have some, as a look at them would, so that they go with
// nobody looking. A round that cannot list or read them leaves them to the next.
func sweepMedia(ctx context.Context, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks) {
	lister, ok := store.(mediaCopyLister)
	if !ok || reader == nil {
		return
	}
	vms, err := lister.ListVMsWithMediaCopies(ctx)
	if err != nil {
		log.Printf("list VMs with ISO copies: %v", err)
		return
	}
	settleMediaOf(ctx, store, provisioner, reader, locks, vms, deletesAtOnce)
}
