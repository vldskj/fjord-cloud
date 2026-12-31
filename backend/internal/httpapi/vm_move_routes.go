package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMMoves is what moving VMs between hosts takes.
type VMMoves struct {
	Store VMMoveStore
	Mover VMMover
	// locks are those of VMs of the router that the moves were given to.
	locks *vpcLocks
}

// vmMovesShown is how long a move that ended is listed.
const vmMovesShown = 7 * 24 * time.Hour

// refuse answers the request and returns false while a VM is being moved, or when that cannot be known: its disks must
// not change on the way. The caller holds the VM's lock.
func (m *VMMoves) refuse(w http.ResponseWriter, r *http.Request, vmID string) bool {
	if m == nil {
		return true
	}
	moving, _, err := m.Store.VMMoving(r.Context(), vmID)
	return answerMoving(w, vmID, moving, err)
}

// tell returns the volume with whether the VM it is attached to is being moved: refuse then refuses to change it.
func (m *VMMoves) tell(ctx context.Context, v domain.Volume) domain.Volume {
	if m == nil || v.VMID == "" {
		return v
	}
	moving, _, err := m.Store.VMMoving(ctx, v.VMID)
	if err != nil {
		log.Printf("volume %s: read whether %s is being moved: %v", v.ID, v.VMID, err)
		return v
	}
	v.VMMoving = moving
	return v
}

// refuseRestarting is refuse for what only a move by a restart is in the way of: it turns the VM off and on by itself.
func (m *VMMoves) refuseRestarting(w http.ResponseWriter, r *http.Request, vmID string) bool {
	if m == nil {
		return true
	}
	_, restarts, err := m.Store.VMMoving(r.Context(), vmID)
	return answerMoving(w, vmID, restarts, err)
}

func answerMoving(w http.ResponseWriter, vmID string, moving bool, err error) bool {
	if err != nil {
		log.Printf("read whether %s is being moved: %v", vmID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not tell whether the virtual machine is being moved; try again")
		return false
	}
	if moving {
		writeError(w, http.StatusConflict, "VM_MOVING", "an admin is moving the virtual machine; try again once it is done")
		return false
	}
	return true
}

// userStops has a move by a restart leave the VM off that its user is about to stop, under the VM's lock. It answers the
// request and returns false when that cannot be written down.
func (m *VMMoves) userStops(w http.ResponseWriter, r *http.Request, vmID string) bool {
	if m == nil {
		return true
	}
	if err := m.Store.UserStopsVM(r.Context(), vmID); err != nil {
		log.Printf("have the move of %s leave it off: %v", vmID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not tell whether the virtual machine is being moved; try again")
		return false
	}
	return true
}

var errVMRestartsToMove = errors.New("the virtual machine is off only while it is moved")

// movesAware is a SnapshotStateReader to which a VM that a move has turned off is not stopped: it starts again by itself,
// and what needs it stopped must not begin.
type movesAware struct {
	SnapshotStateReader
	moves *VMMoves
}

func (m movesAware) VirtualMachineHalted(ctx context.Context, vmID string) (bool, error) {
	_, restarts, err := m.moves.Store.VMMoving(ctx, vmID)
	if err != nil {
		return false, err
	}
	if restarts {
		return false, errVMRestartsToMove
	}
	return m.SnapshotStateReader.VirtualMachineHalted(ctx, vmID)
}

// haltedUnknown answers a request that VirtualMachineHalted gave an error for.
func haltedUnknown(w http.ResponseWriter, err error) {
	if errors.Is(err, errVMRestartsToMove) {
		writeError(w, http.StatusConflict, "VM_MOVING", "an admin is moving the virtual machine; try again once it is done")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not tell whether the virtual machine is stopped; try again")
}

type vmMoveRoutes struct {
	store     Store
	reader    StatusReader
	snapshots SnapshotStateReader
	volumes   VolumeStateReader
	growth    VolumeGrowthReader
	hosts     HostReader
	moves     *VMMoves
	vmLocks   *vpcLocks
}

// registerVMMoveRoutes has the moves of running VMs to other hosts, which only admins get to (WithAccounts).
func registerVMMoveRoutes(router chi.Router, s vmMoveRoutes) {
	const base = "/api/v1/admin/moves"
	on := func(serve http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s.moves == nil || s.hosts == nil {
				writeError(w, http.StatusNotImplemented, "VM_MOVES_DISABLED", "moving virtual machines is turned off")
				return
			}
			serve(w, r)
		}
	}
	router.Get(base, on(s.list))
	router.Post(base+"/{projectID}/{vmID}", on(s.start))
	router.Delete(base+"/{projectID}/{vmID}", on(s.cancel))
}

func (s vmMoveRoutes) list(w http.ResponseWriter, r *http.Request) {
	moves, err := s.moves.Store.ListVMMoves(r.Context(), time.Now().Add(-vmMovesShown))
	if err != nil {
		log.Printf("list moves: %v", err)
		writeError(w, http.StatusInternalServerError, "VM_MOVES_UNAVAILABLE", "failed to list the moves")
		return
	}
	if moves == nil {
		moves = []domain.VMMove{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": moves})
}

func (s vmMoveRoutes) start(w http.ResponseWriter, r *http.Request) {
	var request struct {
		// Host is where it is to go; empty for any.
		Host string `json:"host"`
		// Restart turns the VM off and starts it there, for one that cannot be moved while it runs.
		Restart bool `json:"restart"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid json")
		return
	}
	// Under the VM's lock, so nothing that a move refuses is under way when it begins.
	vm, unlock, ok := s.lockedVM(w, r)
	if !ok {
		return
	}
	defer unlock()
	if !refuseWhileVMReverting(w, vm) || request.Restart && !s.refuseWhileSnapshotting(w, r, vm) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	status, err := s.reader.GetVirtualMachineStatus(ctx, vm)
	var look domain.VMMoveLook
	var hosts []domain.Host
	var others []domain.VMMove
	var growing bool
	if err == nil {
		look, err = s.moves.Mover.Look(ctx, domain.VMMove{VMID: vm.ID})
	}
	if err == nil {
		hosts, err = s.hosts.Hosts(ctx)
	}
	if err == nil {
		others, err = s.moves.Store.ListUnendedVMMoves(ctx)
	}
	if err == nil && !request.Restart {
		growing, err = s.disksGrowing(ctx, vm)
	}
	if err != nil {
		log.Printf("move %s: read the cluster: %v", vm.ID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not read the virtual machine and the hosts; try again")
		return
	}
	switch {
	case status != "Running" || !look.Running || look.Host == "":
		writeError(w, http.StatusConflict, "VM_MOVE_NOT_RUNNING", "only a running virtual machine can be moved")
		return
	case !request.Restart && !look.Movable:
		writeError(w, http.StatusConflict, "VM_NOT_MOVABLE", "the virtual machine cannot be moved while it runs: "+look.NotMovable)
		return
	case request.Restart && !refuseTurningOff(ctx, w, s.store, s.reader, vm):
		return
	case look.DisksChanging: // one that then cannot be made would keep the VM from starting again
		writeError(w, http.StatusConflict, "VM_DISKS_CHANGING", "a disk is being attached to the virtual machine or detached from it; try again once that is done")
		return
	case growing:
		writeError(w, http.StatusConflict, "VM_DISK_GROWING", "a disk of the virtual machine is still growing; try again once that is done")
		return
	}
	if !refuseHost(w, keepRoom(hosts, others), look.Host, request.Host, vm.MemoryBytes) {
		return
	}
	how := "how:running"
	if request.Restart {
		how = "how:restart"
	}
	auditDetail(w, "from:"+look.Host, "to:"+cmp.Or(request.Host, "any"), how)
	user, _ := CurrentUser(r.Context())
	move, err := s.moves.Store.StartVMMove(r.Context(), vm, look.Host, request.Host, request.Restart, user.ID)
	switch {
	case errors.Is(err, storepkg.ErrVMMoving):
		writeError(w, http.StatusConflict, "VM_MOVING", err.Error())
	case errors.Is(err, storepkg.ErrNotFound):
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
	case err != nil:
		log.Printf("move %s: %v", vm.ID, err)
		writeError(w, http.StatusInternalServerError, "VM_MOVE_FAILED", "failed to record the move")
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"data": move})
	}
}

// disksGrowing says whether a disk of a VM has yet to get its size: where the VM goes, the new one would take the size
// it finds for one that the guest has been told of. Where disks do not grow, none ever gets it, and none is waited for.
func (s vmMoveRoutes) disksGrowing(ctx context.Context, vm domain.VirtualMachine) (bool, error) {
	return vmDisksGrowing(ctx, s.store, s.reader, s.volumes, s.growth, vm, true)
}

// vmDisksGrowing is disksGrowing with its readers given.
//
// stoppedToo counts a grow the cluster stopped with an error as growing: a move waits for it, a backup does not, as it
// records the size asked for, which is at least the disk's.
func vmDisksGrowing(ctx context.Context, store Store, reader StatusReader, volumes VolumeStateReader, growth VolumeGrowthReader, vm domain.VirtualMachine, stoppedToo bool) (bool, error) {
	if growth == nil {
		return false, nil
	}
	if grow, err := growth.VolumeGrowthSupported(ctx); err != nil || !grow {
		return false, err
	}
	detail, err := reader.GetVirtualMachineDetail(ctx, vm)
	if err != nil {
		return false, err
	}
	if detail.StateUnread {
		return false, errors.New("the root disk could not be read")
	}
	rootGrowing := detail.RootDiskGrowing && (stoppedToo || detail.RootDiskGrowMessage == "")
	if rootGrowing || volumes == nil {
		return rootGrowing, nil
	}
	attached, err := store.ListVolumesOfVM(ctx, vm.ProjectID, vm.ID)
	if err != nil || len(attached) == 0 {
		return false, err
	}
	states, err := volumes.VolumeStates(ctx, attached)
	if err != nil {
		return false, err
	}
	unread := false
	for _, v := range attached {
		if st := states[v.ID]; st.Growing && (stoppedToo || st.GrowMessage == "") {
			return true, nil
		}
		unread = unread || states[v.ID].GrowthUnread
	}
	if unread {
		return false, errors.New("the sizes of the volumes' disks could not be read")
	}
	return false, nil
}

// refuseWhileSnapshotting refuses a VM that could not be started again because a snapshot of its disks is being taken.
func (s vmMoveRoutes) refuseWhileSnapshotting(w http.ResponseWriter, r *http.Request, vm domain.VirtualMachine) bool {
	attached, err := s.store.ListVolumesOfVM(r.Context(), vm.ProjectID, vm.ID)
	if err != nil {
		writeVolumeError(w, 0, err)
		return false
	}
	ids := make([]string, len(attached))
	for i, v := range attached {
		ids[i] = v.ID
	}
	return refuseWhileSnapshotting(w, r, s.store, s.snapshots, vm.ProjectID, ids) && refuseWhileRootSnapshotting(w, r, s.store, s.snapshots, vm)
}

// keepRoom returns the hosts without the memory that VMs need which are being turned off to start there: they are not on
// their new host yet, so the cluster still says that it is free. One that goes to any host is taken to go to the
// emptiest.
func keepRoom(hosts []domain.Host, moves []domain.VMMove) []domain.Host {
	hosts = slices.Clone(hosts)
	for _, m := range moves {
		if !m.Restarts || m.State != domain.VMMoveWaiting && m.State != domain.VMMoveStopping {
			continue
		}
		to := -1
		for i, h := range hosts {
			if h.Load != nil && h.Name != m.FromHost && (m.ChosenHost == "" || h.Name == m.ChosenHost) && (to < 0 || h.FreeMemory() > hosts[to].FreeMemory()) {
				to = i
			}
		}
		if to >= 0 {
			load := *hosts[to].Load
			load.MemoryBytes += m.MemoryBytes
			hosts[to].Load = &load
		}
	}
	return hosts
}

// refuseHost answers the request and returns false when a VM on a host cannot go to the chosen one, or to any when none
// is chosen. Whether there is room is only refused when that is known: the cluster has the last word.
// A VM whose host does not answer cannot leave it.
func refuseHost(w http.ResponseWriter, hosts []domain.Host, from, chosen string, memory int64) bool {
	if chosen == from {
		writeError(w, http.StatusBadRequest, "HOST_IS_THE_SAME", "the virtual machine is on that host already")
		return false
	}
	if !slices.ContainsFunc(hosts, func(h domain.Host) bool { return h.Name == from && h.Status == domain.HostReady }) {
		writeError(w, http.StatusConflict, "VM_HOST_NOT_READY", "the host that the virtual machine is on does not answer or does not work")
		return false
	}
	others := slices.DeleteFunc(slices.Clone(hosts), func(h domain.Host) bool {
		return h.Name == from || chosen != "" && h.Name != chosen
	})
	if chosen != "" && len(others) == 0 {
		writeError(w, http.StatusNotFound, "HOST_NOT_FOUND", "there is no such host")
		return false
	}
	others = slices.DeleteFunc(others, func(h domain.Host) bool { return !h.RunsVMs() })
	if len(others) == 0 {
		writeError(w, http.StatusConflict, "HOST_UNAVAILABLE", "no other host can run the virtual machine now")
		return false
	}
	if !slices.ContainsFunc(others, func(h domain.Host) bool { return h.Load == nil || h.FreeMemory() >= memory }) {
		writeError(w, http.StatusConflict, "HOST_FULL", "there is not enough memory left for the virtual machine")
		return false
	}
	return true
}

// cancel takes no lock: it only writes down that the move is to be given up, which must not wait for a stuck change.
func (s vmMoveRoutes) cancel(w http.ResponseWriter, r *http.Request) {
	vm, ok := s.readVM(w, r)
	if !ok {
		return
	}
	move, err := s.moves.Store.StopVMMoveOf(r.Context(), vm.ID, domain.VMMoveByAdmin)
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusConflict, "VM_NOT_MOVING", "the virtual machine is not being moved")
		return
	}
	if err != nil {
		log.Printf("cancel the move of %s: %v", vm.ID, err)
		writeError(w, http.StatusInternalServerError, "VM_MOVE_CANCEL_FAILED", "failed to cancel the move")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": move})
}

// lockedVM reads the VM a request is about under its lock, or answers the request and returns false.
func (s vmMoveRoutes) lockedVM(w http.ResponseWriter, r *http.Request) (domain.VirtualMachine, func(), bool) {
	projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
	unlock, ok := lockVMBriefly(w, r, s.vmLocks, projectID, vmID)
	if !ok {
		return domain.VirtualMachine{}, nil, false
	}
	vm, ok := s.readVM(w, r)
	if !ok {
		unlock()
		return domain.VirtualMachine{}, nil, false
	}
	return vm, unlock, true
}

// readVM reads the VM a request is about, or answers the request and returns false.
func (s vmMoveRoutes) readVM(w http.ResponseWriter, r *http.Request) (domain.VirtualMachine, bool) {
	vm, err := s.store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
	if err != nil {
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
		return domain.VirtualMachine{}, false
	}
	return vm, !refuseOtherVM(w, r, "createdAt", vm)
}
