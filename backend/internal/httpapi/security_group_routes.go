package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

var errSecurityGroupProvision = &apiError{http.StatusBadGateway, "SECURITY_GROUP_PROVISION_FAILED", "failed to apply the change to the cluster; nothing was changed"}

// securityGroupError translates a store error; action says what failed, for the log.
func securityGroupError(action string, err error) *apiError {
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		return &apiError{http.StatusNotFound, "SECURITY_GROUP_NOT_FOUND", "security group was not found"}
	case errors.Is(err, storepkg.ErrSecurityGroupInvalid):
		return &apiError{http.StatusBadRequest, "INVALID_SECURITY_GROUP_REQUEST", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupNameTaken):
		return &apiError{http.StatusConflict, "SECURITY_GROUP_NAME_TAKEN", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupIsDefault):
		return &apiError{http.StatusConflict, "SECURITY_GROUP_IS_DEFAULT", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupInUse):
		return &apiError{http.StatusConflict, "SECURITY_GROUP_IN_USE", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupReferenced):
		return &apiError{http.StatusConflict, "SECURITY_GROUP_REFERENCED", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupUnknown):
		return &apiError{http.StatusBadRequest, "INVALID_SECURITY_GROUP", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupRuleInvalid):
		return &apiError{http.StatusBadRequest, "INVALID_SECURITY_GROUP_RULE", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupRuleExists):
		return &apiError{http.StatusConflict, "SECURITY_GROUP_RULE_EXISTS", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupRuleNotFound):
		return &apiError{http.StatusNotFound, "SECURITY_GROUP_RULE_NOT_FOUND", err.Error()}
	default:
		log.Printf("%s: %v", action, err)
		return &apiError{http.StatusInternalServerError, "SECURITY_GROUP_FAILED", "the security group request failed"}
	}
}

// securityGroupRoutes serves security groups. Each change holds the lock of the group's VPC: the cluster is
// given the whole group or the VM's whole group list, so of two changes at once the one written last could
// undo the other.
type securityGroupRoutes struct {
	deps        Dependencies
	store       Store
	provisioner NetworkProvisioner
	locks       *vpcLocks
}

func (s securityGroupRoutes) register(router chi.Router) {
	const groups = "/api/v1/projects/{projectID}/security-groups"
	router.Get(groups, s.list)
	router.Post(groups, s.create)
	router.Get(groups+"/{groupID}", s.get)
	router.Delete(groups+"/{groupID}", s.delete)
	router.Post(groups+"/{groupID}/rules", s.addRules)
	router.Post(groups+"/{groupID}/rules/delete", s.deleteRules)
	router.Delete(groups+"/{groupID}/rules/{ruleID}", s.deleteRule)
	router.Put("/api/v1/projects/{projectID}/vms/{vmID}/security-groups", s.setVirtualMachineGroups)
}

// changeTimeout bounds a change once it has started.
const changeTimeout = 30 * time.Second

// changeContext is the context to make a change in. It outlives the client: a request that stopped between
// the database and the cluster would leave a rule saved but not enforced, or deleted but still open.
func changeContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), changeTimeout)
}

// lock takes a VPC's lock, or answers 503 and returns nil.
func (s securityGroupRoutes) lock(w http.ResponseWriter, r *http.Request, networkID string) func() {
	unlock, err := s.locks.lock(r.Context(), vpcLock(networkID))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
		return nil
	}
	return unlock
}

// lockGroup takes the lock of the VPC of the request's group and returns the group, or answers with an error
// and returns a nil unlock.
func (s securityGroupRoutes) lockGroup(w http.ResponseWriter, r *http.Request) (domain.SecurityGroupDetail, func()) {
	group, err := s.store.GetSecurityGroup(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "groupID"))
	if err != nil {
		securityGroupError("read security group", err).write(w)
		return domain.SecurityGroupDetail{}, nil
	}
	unlock := s.lock(w, r, group.NetworkID)
	if unlock == nil {
		return group, nil
	}
	// Again under the lock: its rules may have changed while this waited.
	if group, err = s.store.GetSecurityGroup(r.Context(), group.ProjectID, group.ID); err != nil {
		unlock()
		securityGroupError("read security group", err).write(w)
		return group, nil
	}
	return group, unlock
}

// change is what became of a changed group.
type change int

const (
	changeFailed  change = iota // it is undone, and the request is answered
	changePending               // it is saved, and the network does not have all of it yet
	changeDone
)

// applyOrUndo writes a changed group to the cluster and waits until the network has it. If that fails it puts back the
// rules it had before, first in the cluster and then in the database, and answers 502. The change stays when half of it
// is in the cluster and cannot be taken back: what the network has is then at worst what the database says, and the sync
// loop does the rest.
func (s securityGroupRoutes) applyOrUndo(ctx context.Context, w http.ResponseWriter, before domain.SecurityGroupDetail, undo func(ctx context.Context) error) change {
	group, err := s.store.GetSecurityGroup(ctx, before.ProjectID, before.ID)
	if err == nil {
		err = s.provisioner.ChangeSecurityGroup(ctx, group)
	}
	if err == nil {
		return changeDone
	}
	log.Printf("apply security group %s: %v", before.ID, err)
	if errors.Is(err, domain.ErrSecurityGroupPending) {
		return changePending
	}
	// The change may have used up its time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	half := errors.Is(err, domain.ErrSecurityGroupHalfWritten)
	if err := s.provisioner.ApplySecurityGroup(ctx, before); err != nil {
		log.Printf("put back the rules of security group %s: %v", before.ID, err)
		if half {
			return changePending
		}
	}
	if err := undo(ctx); err != nil {
		log.Printf("undo change to security group %s: %v", before.ID, err)
		return changePending
	}
	errSecurityGroupProvision.write(w)
	return changeFailed
}

func (s securityGroupRoutes) list(w http.ResponseWriter, r *http.Request) {
	groups, err := s.store.ListSecurityGroups(r.Context(), chi.URLParam(r, "projectID"), r.URL.Query().Get("networkId"))
	if err != nil {
		securityGroupError("list security groups", err).write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": groups})
}

func (s securityGroupRoutes) get(w http.ResponseWriter, r *http.Request) {
	projectID, groupID := chi.URLParam(r, "projectID"), chi.URLParam(r, "groupID")
	group, err := s.store.GetSecurityGroup(r.Context(), projectID, groupID)
	if err != nil {
		securityGroupError("read security group", err).write(w)
		return
	}
	vms, err := s.store.ListSecurityGroupVMs(r.Context(), projectID, groupID)
	if err != nil {
		securityGroupError("list security group VMs", err).write(w)
		return
	}
	containers, err := s.store.ListSecurityGroupContainers(r.Context(), projectID, groupID)
	if err != nil {
		securityGroupError("list security group containers", err).write(w)
		return
	}
	// One limit for all that is read in the cluster: the page waits for it.
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	unread := false
	if len(vms) > 0 && s.deps.NetworkStatusReader != nil {
		ips, err := s.deps.NetworkStatusReader.VirtualMachineIPs(ctx, projectID)
		if err != nil { // the rest of the group is still useful
			log.Printf("read VM addresses of %s: %v", projectID, err)
			unread = true
		}
		for i := range vms {
			vms[i].PrivateIP = ips[vms[i].ID]
		}
	}
	applying, rulesUnread := false, false
	if !s.deps.VPCNetworkingUnavailable {
		applied, err := s.provisioner.SecurityGroupApplied(ctx, group)
		if err != nil { // the rest of the group is still useful
			log.Printf("read security group %s in the cluster: %v", groupID, err)
			rulesUnread = true
		}
		applying = err == nil && !applied
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": struct {
		domain.SecurityGroupDetail
		VMs        []domain.SecurityGroupVM `json:"vms"`
		Containers []domain.SecurityGroupVM `json:"containers"`
		// AddressesUnread says that the addresses of VMs could not be read. One that is off has none either.
		AddressesUnread bool `json:"addressesUnread,omitempty"`
		// Applying says that the network does not have the rules as they are here. One that was removed may still be open.
		Applying bool `json:"applying,omitempty"`
		// RulesUnread says that this could not be read.
		RulesUnread bool `json:"rulesUnread,omitempty"`
	}{group, vms, containers, unread, applying, rulesUnread}})
}

func (s securityGroupRoutes) create(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	projectID := chi.URLParam(r, "projectID")
	var request struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		NetworkID   string `json:"networkId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	if strings.TrimSpace(request.Name) == "" || request.NetworkID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_SECURITY_GROUP_REQUEST", "name and networkId are required")
		return
	}
	// Before the lock and under it: the VPC may have been deleted meanwhile.
	unread := func() bool {
		_, err := s.store.GetNetwork(r.Context(), projectID, request.NetworkID)
		if errors.Is(err, storepkg.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NETWORK_NOT_FOUND", "network was not found")
		} else if err != nil {
			securityGroupError("read the vpc of a new security group", err).write(w)
		}
		return err != nil
	}
	if unread() {
		return
	}
	unlock := s.lock(w, r, request.NetworkID)
	if unlock == nil {
		return
	}
	defer unlock()
	if unread() {
		return
	}
	ctx, cancel := changeContext(r)
	defer cancel()
	group, err := s.store.CreateSecurityGroup(ctx, projectID, request.NetworkID, request.Name, request.Description)
	if err != nil {
		securityGroupError("create security group", err).write(w)
		return
	}
	if err := s.provisioner.ApplySecurityGroup(ctx, group); err != nil {
		log.Printf("apply security group %s: %v", group.ID, err)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		if err := s.store.DeleteSecurityGroup(ctx, projectID, group.ID); err != nil {
			log.Printf("roll back security group %s: %v", group.ID, err)
		}
		deleteSecurityGroupResources(ctx, s.provisioner, []domain.SecurityGroup{group.SecurityGroup})
		errSecurityGroupProvision.write(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": group})
}

// refuseWhileVMStops answers 409 with code and returns true while an instance still has one of the groups. A
// deleted VM runs on for a while as it shuts down, and without its groups its ports would be open until then.
func refuseWhileVMStops(ctx context.Context, w http.ResponseWriter, deps Dependencies, projectID string, groups []domain.SecurityGroup, code, message string) bool {
	if deps.NetworkStatusReader == nil || len(groups) == 0 {
		return false
	}
	used, err := deps.NetworkStatusReader.SecurityGroupsInUse(ctx, projectID, groups)
	if err != nil {
		log.Printf("look for VM instances of security groups: %v", err)
		errSecurityGroupProvision.write(w)
		return true
	}
	if used {
		writeError(w, http.StatusConflict, code, message)
	}
	return used
}

func (s securityGroupRoutes) delete(w http.ResponseWriter, r *http.Request) {
	group, unlock := s.lockGroup(w, r)
	if unlock == nil {
		return
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	// Read it again: a VM may have been deleted while this waited for the lock.
	group, err := s.store.GetSecurityGroup(ctx, group.ProjectID, group.ID)
	if err != nil {
		securityGroupError("read security group", err).write(w)
		return
	}
	if group.VMCount == 0 && refuseWhileVMStops(ctx, w, s.deps, group.ProjectID, []domain.SecurityGroup{group.SecurityGroup},
		"SECURITY_GROUP_VM_STOPPING", "a deleted virtual machine that used this group is still shutting down; try again shortly") {
		return
	}
	if err := s.store.DeleteSecurityGroup(ctx, group.ProjectID, group.ID); err != nil {
		securityGroupError("delete security group", err).write(w)
		return
	}
	deleteSecurityGroupResources(ctx, s.provisioner, []domain.SecurityGroup{group.SecurityGroup})
	w.WriteHeader(http.StatusNoContent)
}

// addRules adds the request's rules together: a refused one leaves the group as it was.
func (s securityGroupRoutes) addRules(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	var request struct {
		Rules []domain.SecurityGroupRuleInput `json:"rules"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	group, unlock := s.lockGroup(w, r)
	if unlock == nil {
		return
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	rules, err := s.store.AddSecurityGroupRules(ctx, group.ProjectID, group.ID, request.Rules)
	if err != nil {
		securityGroupError("add security group rules", err).write(w)
		return
	}
	state := s.applyOrUndo(ctx, w, group, func(ctx context.Context) error {
		ids := make([]string, len(rules))
		for i := range rules {
			ids[i] = rules[i].ID
		}
		_, err := s.store.DeleteSecurityGroupRules(ctx, group.ProjectID, group.ID, ids)
		return err
	})
	if state != changeFailed {
		writeJSON(w, http.StatusCreated, map[string]any{"data": rules, "applying": state == changePending})
	}
}

func (s securityGroupRoutes) deleteRule(w http.ResponseWriter, r *http.Request) {
	s.removeRules(w, r, []string{chi.URLParam(r, "ruleID")})
}

// deleteRules deletes the request's rules together, which the network takes as long for as one. One that is gone already
// is no reason to keep the others.
func (s securityGroupRoutes) deleteRules(w http.ResponseWriter, r *http.Request) {
	var request struct {
		RuleIDs []string `json:"ruleIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	if len(request.RuleIDs) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID_SECURITY_GROUP_RULE", "ruleIds is required")
		return
	}
	s.removeRules(w, r, request.RuleIDs)
}

func (s securityGroupRoutes) removeRules(w http.ResponseWriter, r *http.Request, ruleIDs []string) {
	group, unlock := s.lockGroup(w, r)
	if unlock == nil {
		return
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	rules, err := s.store.DeleteSecurityGroupRules(ctx, group.ProjectID, group.ID, ruleIDs)
	if err != nil {
		securityGroupError("delete security group rules", err).write(w)
		return
	}
	state := s.applyOrUndo(ctx, w, group, func(ctx context.Context) error {
		return s.store.RestoreSecurityGroupRules(ctx, group.ID, rules)
	})
	switch state {
	case changePending: // the rules may still be open
		writeJSON(w, http.StatusAccepted, map[string]any{"applying": true})
	case changeDone:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s securityGroupRoutes) setVirtualMachineGroups(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
	var request struct {
		SecurityGroupIDs []string `json:"securityGroupIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	if len(request.SecurityGroupIDs) == 0 {
		writeError(w, http.StatusBadRequest, "SECURITY_GROUP_REQUIRED", "a virtual machine needs at least one security group")
		return
	}
	_, subnet, ok := s.vmForGroups(r.Context(), w, r, projectID, vmID)
	if !ok {
		return
	}
	unlock := s.lock(w, r, subnet.NetworkID)
	if unlock == nil {
		return
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	// Read again under the lock: the VM may have been made again meanwhile, elsewhere too.
	lockedNetwork := subnet.NetworkID
	vm, subnet, ok := s.vmForGroups(ctx, w, r, projectID, vmID)
	if !ok {
		return
	}
	if subnet.NetworkID != lockedNetwork {
		writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the virtual machine was just replaced; try again")
		return
	}
	before, err := s.store.ListVirtualMachineSecurityGroups(ctx, projectID, vmID)
	if err != nil {
		securityGroupError("list VM security groups", err).write(w)
		return
	}
	groups, err := s.store.SetVirtualMachineSecurityGroups(ctx, projectID, vmID, request.SecurityGroupIDs)
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
		return
	}
	if err != nil {
		securityGroupError("set VM security groups", err).write(w)
		return
	}
	if err := swapGroups(ctx, before, groups, func(groups []domain.SecurityGroupRef) error {
		return s.provisioner.SetVirtualMachineSecurityGroups(ctx, vm, subnet, groups)
	}); err != nil {
		log.Printf("apply security groups of VM %s: %v", vmID, err)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		ids := make([]string, len(before))
		for i, g := range before {
			ids[i] = g.ID
		}
		if _, err := s.store.SetVirtualMachineSecurityGroups(ctx, projectID, vmID, ids); err != nil {
			log.Printf("undo security groups of VM %s: %v", vmID, err)
		} else if err := s.provisioner.SetVirtualMachineSecurityGroups(ctx, vm, subnet, before); err != nil {
			log.Printf("apply security groups of VM %s after undoing a change: %v", vmID, err)
		}
		errSecurityGroupProvision.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": groups})
}

// swapPause is how long a port has both the groups it had and those it gets.
var swapPause = 2 * time.Second

// swapGroups replaces the groups of a port with set. When some go and others come it has all of them for a moment, as
// the network puts a port into one group after the other.
func swapGroups(ctx context.Context, before, after []domain.SecurityGroupRef, set func([]domain.SecurityGroupRef) error) error {
	in := func(groups []domain.SecurityGroupRef) func(domain.SecurityGroupRef) bool {
		return func(g domain.SecurityGroupRef) bool {
			return slices.ContainsFunc(groups, func(x domain.SecurityGroupRef) bool { return x.OVNName == g.OVNName })
		}
	}
	gone := slices.DeleteFunc(slices.Clone(before), in(after))
	if come := slices.DeleteFunc(slices.Clone(after), in(before)); len(gone) > 0 && len(come) > 0 {
		if err := set(append(slices.Clone(after), gone...)); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(swapPause):
		}
	}
	return set(after)
}

// vmForGroups reads the VM whose groups a request changes, and its subnet. When it reports false, it has answered.
func (s securityGroupRoutes) vmForGroups(ctx context.Context, w http.ResponseWriter, r *http.Request, projectID, vmID string) (domain.VirtualMachine, domain.Subnet, bool) {
	vm, err := s.store.GetVirtualMachine(ctx, projectID, vmID)
	if err != nil {
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
		return vm, domain.Subnet{}, false
	}
	if refuseOtherVM(w, r, "createdAt", vm) || !refuseWhileVMDeleting(w, vm) {
		return vm, domain.Subnet{}, false
	}
	if vm.SubnetID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_SECURITY_GROUP", "security groups apply only to virtual machines on a vpc subnet")
		return vm, domain.Subnet{}, false
	}
	subnet, err := s.store.GetSubnet(ctx, projectID, vm.SubnetID)
	if err != nil {
		log.Printf("read subnet %s of VM %s: %v", vm.SubnetID, vmID, err)
		writeError(w, http.StatusInternalServerError, "SUBNET_LOOKUP_FAILED", "failed to look up subnet")
		return vm, subnet, false
	}
	return vm, subnet, true
}

// applyNetworkSecurityGroups writes a new VPC's groups, its default one, to the cluster.
func applyNetworkSecurityGroups(ctx context.Context, store Store, provisioner NetworkProvisioner, network domain.Network) error {
	groups, err := store.ListSecurityGroups(ctx, network.ProjectID, network.ID)
	if err != nil {
		return err
	}
	for _, g := range groups {
		group, err := store.GetSecurityGroup(ctx, network.ProjectID, g.ID)
		if err != nil {
			return err
		}
		if err := provisioner.ApplySecurityGroup(ctx, group); err != nil {
			return err
		}
	}
	return nil
}

// deleteSecurityGroupResources removes groups already deleted from the database from the cluster. A failure is
// only logged: no VM uses them, and the API deletes leftovers when it starts.
func deleteSecurityGroupResources(ctx context.Context, provisioner NetworkProvisioner, groups []domain.SecurityGroup) {
	for _, g := range groups {
		if err := provisioner.DeleteSecurityGroup(ctx, g); err != nil {
			log.Printf("delete security group %s resources: %v", g.ID, err)
		}
	}
}
