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
}

// vmMovesShown is how long a move that ended is listed.
const vmMovesShown = 7 * 24 * time.Hour

// refuse answers the request and returns false while a VM is being moved, or when that cannot be known: its disks must
// not change on the way. The caller holds the VM's lock.
func (m *VMMoves) refuse(w http.ResponseWriter, r *http.Request, vmID string) bool {
	if m == nil {
		return true
	}
	moving, err := m.Store.VMMoving(r.Context(), vmID)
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

type vmMoveRoutes struct {
	store   Store
	reader  StatusReader
	hosts   HostReader
	moves   *VMMoves
	vmLocks *vpcLocks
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
	if !refuseWhileVMReverting(w, vm) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	status, err := s.reader.GetVirtualMachineStatus(ctx, vm)
	var look domain.VMMoveLook
	var hosts []domain.Host
	if err == nil {
		look, err = s.moves.Mover.Look(ctx, domain.VMMove{VMID: vm.ID})
	}
	if err == nil {
		hosts, err = s.hosts.Hosts(ctx)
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
	case !look.Movable:
		writeError(w, http.StatusConflict, "VM_NOT_MOVABLE", "the virtual machine cannot be moved while it runs: "+look.NotMovable)
		return
	}
	if !refuseHost(w, hosts, look.Host, request.Host, vm.MemoryBytes) {
		return
	}
	auditDetail(w, "from:"+look.Host, "to:"+cmp.Or(request.Host, "any"))
	user, _ := CurrentUser(r.Context())
	move, err := s.moves.Store.StartVMMove(r.Context(), vm, look.Host, request.Host, user.ID)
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
