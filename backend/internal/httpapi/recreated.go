package httpapi

import (
	"net/http"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMs, images, VPCs and subnets have IDs made from their names, so one that is deleted and made again has the ID of
// the one before. A delete can therefore say which it means with ?createdAt=, as it was read, and so can starting,
// stopping and restarting a VM. Other changes to a VM say it so too, or with ?vmCreatedAt= where the body names the VM,
// and the listeners of a load balancer in vmCreatedAt by VM ID.
// A request that does not say means whichever there is.

// createdAtParam reads which one a request means; zero is any. When it reports false, it has answered.
func createdAtParam(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	return timeParam(w, r, "createdAt")
}

func timeParam(w http.ResponseWriter, r *http.Request, name string) (time.Time, bool) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return time.Time{}, true
	}
	createdAt, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_CREATED_AT", name+" must be the createdAt of the one that is meant")
		return time.Time{}, false
	}
	return createdAt, true
}

// refuseRecreated answers a request that means another than the one there is, and reports whether it did. A delete calls
// it with what was read under the lock it holds, and so does stopping, except the force stop of one being deleted.
func refuseRecreated(w http.ResponseWriter, meant, createdAt time.Time) bool {
	if meant.IsZero() || meant.Equal(createdAt) {
		return false
	}
	writeError(w, http.StatusConflict, "RECREATED", storepkg.ErrRecreated.Error())
	return true
}

// refuseOtherVM answers a change that says in param that it means another VM than vm, and reports whether it did.
func refuseOtherVM(w http.ResponseWriter, r *http.Request, param string, vm domain.VirtualMachine) bool {
	meant, ok := timeParam(w, r, param)
	return !ok || refuseRecreated(w, meant, vm.CreatedAt)
}
