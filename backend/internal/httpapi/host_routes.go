package httpapi

import (
	"context"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// HostReader tells of the servers that VMs run on. See kubevirt.StatusReader.
type HostReader interface {
	Hosts(ctx context.Context) ([]domain.Host, error)
	// HostVMs has what runs on a host, with IDs for names.
	HostVMs(ctx context.Context, host string) ([]domain.HostVM, error)
}

// hostAnswer is a host with what is left to give out on it.
type hostAnswer struct {
	domain.Host
	FreeMemoryBytes int64 `json:"freeMemoryBytes"`
	// Usage is what the host uses now; nil when that is not known.
	Usage *domain.HostUsage `json:"usage,omitempty"`
}

// registerHostRoutes has the hosts, which only admins get to (WithAccounts).
func registerHostRoutes(router chi.Router, store Store, hosts HostReader, usage HostUsageStore) {
	list := func(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc, []domain.Host, bool) {
		if hosts == nil {
			writeError(w, http.StatusNotImplemented, "HOSTS_DISABLED", "there is no cluster to read hosts from")
			return nil, nil, nil, false
		}
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		found, err := hosts.Hosts(ctx)
		if err != nil {
			cancel()
			log.Printf("read the hosts: %v", err)
			writeError(w, http.StatusServiceUnavailable, "HOSTS_UNAVAILABLE", "the cluster did not tell of its hosts")
			return nil, nil, nil, false
		}
		return ctx, cancel, found, true
	}

	router.Get("/api/v1/admin/hosts", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel, found, ok := list(w, r)
		if !ok {
			return
		}
		defer cancel()
		used := usageOfHosts(ctx, usage, "")
		answer := make([]hostAnswer, len(found))
		for i, host := range found {
			answer[i] = hostAnswer{host, host.FreeMemory(), used[host.Name]}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": answer})
	})

	router.Get("/api/v1/admin/hosts/{hostName}", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel, found, ok := list(w, r)
		if !ok {
			return
		}
		defer cancel()
		for _, host := range found {
			if host.Name != hostNameParam(r) {
				continue
			}
			answer := struct {
				hostAnswer
				VMs       []domain.HostVM `json:"virtualMachines"`
				VMsUnread bool            `json:"virtualMachinesUnread,omitempty"`
			}{hostAnswer: hostAnswer{host, host.FreeMemory(), usageOfHosts(ctx, usage, host.Name)[host.Name]}}
			vms, err := hosts.HostVMs(ctx, host.Name)
			if err != nil {
				log.Printf("read what runs on host %s: %v", host.Name, err)
				answer.VMsUnread = true
			}
			answer.VMs = nameHostVMs(r.Context(), store, host, vms)
			writeJSON(w, http.StatusOK, map[string]any{"data": answer})
			return
		}
		writeError(w, http.StatusNotFound, "HOST_NOT_FOUND", "there is no such host")
	})
}

// nameHostVMs fills in what the database knows of the VMs. How those of a host that does not answer are nobody knows:
// the cluster still has what it said last.
func nameHostVMs(ctx context.Context, store Store, host domain.Host, vms []domain.HostVM) []domain.HostVM {
	if len(vms) == 0 {
		return []domain.HostVM{}
	}
	ids := make([]string, len(vms))
	for i, vm := range vms {
		ids[i] = vm.ID
	}
	names, err := store.NameHostVMs(ctx, ids)
	if err != nil {
		log.Printf("read the names of what runs on host %s: %v", host.Name, err)
	}
	for i := range vms {
		if named, ok := names[vms[i].ID]; ok {
			vms[i].Name, vms[i].ProjectID, vms[i].ProjectName, vms[i].ClusterID = named.Name, named.ProjectID, named.ProjectName, named.ClusterID
			vms[i].CreatedAt = named.CreatedAt
		}
		if host.Status == domain.HostNoAnswer {
			vms[i].Status = statusUnknown
		}
	}
	return vms
}
