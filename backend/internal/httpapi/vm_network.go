package httpapi

import (
	"errors"
	"log"
	"net/http"

	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// checkVMNetwork checks the network a new VM asks for, before anything is locked: a subnet when the cluster has VPC
// networking, the default network when it has none, and a private IP only with a subnet.
func checkVMNetwork(w http.ResponseWriter, deps Dependencies, subnetID, privateIP string) bool {
	if subnetID != "" && deps.VPCNetworkingUnavailable {
		writeError(w, http.StatusConflict, "VPC_NETWORKING_UNAVAILABLE", "this cluster has no VPC networking; create the VM on the default network")
		return false
	}
	// The default network is only for clusters without VPC networking.
	if subnetID == "" && !deps.VPCNetworkingUnavailable {
		writeError(w, http.StatusBadRequest, "SUBNET_REQUIRED", "subnetId is required")
		return false
	}
	if privateIP != "" && subnetID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_PRIVATE_IP", "privateIp needs a subnetId")
		return false
	}
	return true
}

// holdVMNetwork takes the lock of a new VM's VPC, checks its subnet can take it, and reserves its chosen address.
// The caller holds the VPC lock until the VM is in the cluster, so a change to its security groups cannot come in
// between and be overwritten, and calls releaseIP when there will be no VM record.
func holdVMNetwork(w http.ResponseWriter, r *http.Request, deps Dependencies, store Store, networkProvisioner NetworkProvisioner,
	locks *vpcLocks, projectID, subnetID, privateIP string) (unlock func(), releaseIP func(), ok bool) {
	unlock, releaseIP = func() {}, func() {}
	if subnetID == "" {
		return unlock, releaseIP, true
	}
	subnet, err := store.GetSubnet(r.Context(), projectID, subnetID)
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "INVALID_SUBNET", "subnetId not found in this project")
		return unlock, releaseIP, false
	}
	if err != nil {
		log.Printf("create virtual machine: read subnet %s: %v", subnetID, err)
		writeError(w, http.StatusInternalServerError, "VM_CREATE_FAILED", "failed to create virtual machine")
		return unlock, releaseIP, false
	}
	unlockVPC, err := locks.lock(r.Context(), vpcLock(subnet.NetworkID))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
		return unlock, releaseIP, false
	}
	if apiErr := refuseUnusableSubnet(r.Context(), deps, subnet); apiErr != nil {
		unlockVPC()
		apiErr.write(w)
		return unlock, releaseIP, false
	}
	if privateIP != "" {
		if apiErr := reservePrivateIP(r.Context(), deps, store, networkProvisioner, subnet, privateIP); apiErr != nil {
			unlockVPC()
			apiErr.write(w)
			return unlock, releaseIP, false
		}
		releaseIP = func() { releasePrivateIP(r.Context(), networkProvisioner, subnet, privateIP) }
	}
	return unlockVPC, releaseIP, true
}
