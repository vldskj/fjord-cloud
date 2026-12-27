package httpapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// kubernetesWorkersTimeout is how long one round may spend on the workers of a cluster. The loop goes from one
// cluster to the next, so a user's cluster that answers slowly must not hold it up for long.
const kubernetesWorkersTimeout = 20 * time.Second

// kubernetesUnseen is how long the loop may go without a look at a worker before it knows nothing of the time before.
// A round over all clusters stays below it, unless their API servers are down.
const kubernetesUnseen = 2 * time.Minute

// workerSeen is how a worker's node was when the loop looked last, and since when it has been so.
type workerSeen struct {
	ready       bool
	since, last time.Time
}

// see puts on a worker since when it has been as it was just seen. That is not in the database: the time the API was
// down, or a cluster could not be asked, would count, and so would all that passed before a database was restored.
func (s *KubernetesSync) see(w *domain.KubernetesWorker, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.seen[w.ID]
	if !ok || seen.ready != w.Ready || now.Sub(seen.last) > s.unseen() {
		seen = workerSeen{ready: w.Ready, since: now}
	}
	seen.last = now
	s.seen[w.ID] = seen
	setSeen(w, seen)
}

// unseen is kubernetesUnseen, or more while a round takes long, as when many clusters do not answer: a worker is only
// looked at once in each. s.mu is held.
func (s *KubernetesSync) unseen() time.Duration { return max(kubernetesUnseen, 2*s.roundTook) }

func setSeen(w *domain.KubernetesWorker, seen workerSeen) {
	w.ReadySince, w.NotReadySince = time.Time{}, time.Time{}
	if seen.ready {
		w.ReadySince = seen.since
	} else {
		w.NotReadySince = seen.since
	}
}

// forgetWorkers drops what was seen of workers that are gone.
func (s *KubernetesSync) forgetWorkers(clusters []domain.KubernetesCluster) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.seen, func(id string, _ workerSeen) bool {
		return !slices.ContainsFunc(clusters, func(k domain.KubernetesCluster) bool {
			return slices.ContainsFunc(k.Workers, func(w domain.KubernetesWorker) bool { return w.ID == id })
		})
	})
}

// explainAlone says of a cluster's only worker that it is broken and that nothing takes its place.
func (s *KubernetesSync) explainAlone(k *domain.KubernetesCluster) {
	if k.WorkerCount != 1 || len(k.Workers) != 1 || !k.Workers[0].DeletingAt.IsZero() {
		return
	}
	s.mu.Lock()
	seen, ok := s.seen[k.Workers[0].ID]
	unseen := s.unseen()
	s.mu.Unlock()
	w := k.Workers[0]
	if !ok || seen.ready != w.Ready || time.Since(seen.last) > unseen {
		return
	}
	if setSeen(&w, seen); w.Broken(time.Now()) {
		k.Workers[0].Reason = domain.KubernetesWorkerAlone
	}
}

// tenantError is an error from inside a user's cluster. Its users decide what it says, so in the log it is quoted,
// which leaves it on one line, and cut. Nobody may conclude from it that something of ours is not there.
func tenantError(err error) error {
	if err == nil {
		return nil
	}
	const most = 300
	text := err.Error()
	if len(text) > most {
		text = text[:most] + "..."
	}
	return tenantFailure{strconv.QuoteToASCII(text), err}
}

type tenantFailure struct {
	text string
	err  error // which readonly looks at
}

func (e tenantFailure) Error() string { return e.text }
func (e tenantFailure) Unwrap() error { return e.err }

// removeLateWorkers takes away the workers whose pods had their time to leave. It asks only our own cluster, so
// nothing the users of a cluster do keeps a VM.
func (s *KubernetesSync) removeLateWorkers(ctx context.Context, k domain.KubernetesCluster) error {
	if k.Deleting {
		return nil // then all go anyway
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesWorkersTimeout)
	defer cancel()
	var errs []error
	silent := false
	for _, w := range k.Workers {
		if w.DeletingAt.IsZero() || time.Since(w.DeletingAt) < domain.KubernetesDrainTimeout {
			continue
		}
		if gone, err := s.deleteWorkerVM(ctx, w.ID); err != nil || !gone {
			errs = append(errs, err)
			continue
		}
		if w.Joined {
			// Kubernetes waits for the pods of a node without a machine until the node goes too, so this is tried
			// for a while.
			var err error
			if !silent {
				nodeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				err = s.k.Tenants.DeleteNode(nodeCtx, k.ID, w.ID)
				cancel()
			}
			if err != nil {
				silent = true // the others would only cost time in this round
				errs = append(errs, tenantError(err))
			}
			if silent && time.Since(w.DeletingAt) < domain.KubernetesLeaveTimeout {
				continue
			}
		}
		if err := s.k.Store.DeleteKubernetesWorker(ctx, w.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// workers takes the workers of a cluster with a ready control plane one step on. It does not hold the lock of the
// VPC: only this loop changes workers, and a subnet with a cluster cannot go.
func (s *KubernetesSync) workers(ctx context.Context, k domain.KubernetesCluster, running string) error {
	if k.WorkerCount == 0 && len(k.Workers) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesWorkersTimeout)
	defer cancel()
	var errs []error
	if !k.HasNetwork {
		// Only once: users may put another in its place. Workers come also without it, not ready.
		if err := s.k.Tenants.InstallNetwork(ctx, k.ID); err != nil {
			errs = append(errs, tenantError(fmt.Errorf("pod network: %w", err)))
		} else if err := s.k.Store.SetKubernetesNetwork(ctx, k.ID); err != nil {
			errs = append(errs, err)
		}
	}
	names := make([]string, len(k.Workers))
	for i, w := range k.Workers {
		names[i] = w.ID
	}
	nodes, err := s.k.Tenants.Nodes(ctx, k.ID, names)
	if err != nil {
		return errors.Join(append(errs, tenantError(err))...)
	}
	for i := range k.Workers {
		if ctx.Err() != nil && len(errs) > 0 {
			break // what used up the time is told, and the rest would only fail for that
		}
		w := &k.Workers[i]
		ready, joined := nodes[w.ID]
		if joined && !w.Joined {
			// First the token: once the worker counts as joined nobody looks for it again.
			if err := s.k.Tenants.DeleteJoinTokens(ctx, k.ID, w.ID); err != nil {
				errs = append(errs, tenantError(err))
				continue
			}
		}
		if (joined && !w.Joined) || ready != w.Ready {
			if err := s.k.Store.SetKubernetesWorkerNode(ctx, w.ID, joined, ready); err != nil {
				errs = append(errs, err)
				continue
			}
			w.Joined, w.Ready = w.Joined || joined, ready
		}
		if w.Joined { // one that has yet to join is not broken
			s.see(w, time.Now())
		}
		if !w.DeletingAt.IsZero() {
			if err := s.removeWorker(ctx, k, *w, joined); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// A kubelet must not be newer than its API server, so new workers wait for the upgrade of the control plane.
	if running == k.Version && (ctx.Err() == nil || len(errs) == 0) {
		if err := s.changeWorkers(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeWorker takes a worker's pods off it and then the worker away, over as many rounds as that needs. The
// cluster's users can refuse this; removeLateWorkers does not ask them.
func (s *KubernetesSync) removeWorker(ctx context.Context, k domain.KubernetesCluster, w domain.KubernetesWorker, joined bool) error {
	// Nothing on a broken worker says when its pods have left, so they get no time to. They may still run, and start
	// elsewhere once the node is gone, so the VM goes first.
	broken := w.Broken(time.Now())
	if broken {
		if gone, err := s.deleteWorkerVM(ctx, w.ID); err != nil || !gone {
			return err
		}
	}
	if joined && !broken {
		if left, err := s.k.Tenants.Drain(ctx, k.ID, w.ID); err != nil || left > 0 {
			return tenantError(err)
		}
	}
	if err := s.k.Tenants.DeleteJoinTokens(ctx, k.ID, w.ID); err != nil {
		return tenantError(err)
	}
	if joined {
		if err := s.k.Tenants.DeleteNode(ctx, k.ID, w.ID); err != nil {
			return tenantError(err)
		}
	}
	if !broken {
		if gone, err := s.deleteWorkerVM(ctx, w.ID); err != nil || !gone {
			return err
		}
	}
	return s.k.Store.DeleteKubernetesWorker(ctx, w.ID)
}

// deleteWorkerVM says whether a worker's VM and disk are gone.
func (s *KubernetesSync) deleteWorkerVM(ctx context.Context, id string) (bool, error) {
	if err := s.k.Workers.Delete(ctx, id); err != nil {
		return false, fmt.Errorf("delete worker %s: %w", id, err)
	}
	if vm, disk, _, err := s.k.Workers.Exists(ctx, id); err != nil || vm || disk {
		return false, err
	}
	return true, nil
}

// removeWorkers takes away all workers of a cluster that goes, and says whether they are gone. Their pods get no
// time to leave: they have nowhere to go.
func (s *KubernetesSync) removeWorkers(ctx context.Context, k domain.KubernetesCluster) (bool, error) {
	all := true
	var errs []error
	for _, w := range k.Workers {
		gone, err := s.deleteWorkerVM(ctx, w.ID)
		if gone {
			err = s.k.Store.DeleteKubernetesWorker(ctx, w.ID)
		}
		if err != nil {
			errs = append(errs, err)
		}
		all = all && gone && err == nil
	}
	return all, errors.Join(errs...)
}

// changeWorkers starts to add and remove workers, and makes the VMs that are missing.
func (s *KubernetesSync) changeWorkers(ctx context.Context, k domain.KubernetesCluster) error {
	add, remove := domain.PlanKubernetesWorkers(k, time.Now())
	var ready bool
	var imageErr error
	if add > 0 {
		// Before the record: the time to join runs from there.
		ready, imageErr = s.k.Workers.ImageReady(ctx)
		s.setImage(ready, imageErr)
	}
	wait := add > 0 && !ready
	if wait {
		add = 0
		// One that is to be replaced stays until there can be another.
		remove = slices.DeleteFunc(remove, func(id string) bool {
			return slices.ContainsFunc(k.Workers, func(w domain.KubernetesWorker) bool { return w.ID == id && w.Replacing })
		})
	}
	if add > 0 || len(remove) > 0 {
		// The user's cluster may have taken long to answer since k was read.
		changed, err := s.k.Store.ChangeKubernetesWorkers(ctx, k, add, remove)
		if errors.Is(err, storepkg.ErrKubernetesChanged) || errors.Is(err, storepkg.ErrKubernetesDeleting) {
			return nil // the next round goes by what is wanted now
		}
		if err != nil {
			return errors.Join(imageErr, err)
		}
		k = changed
	}
	if wait {
		return imageErr
	}
	for _, w := range k.Workers {
		if w.Joined || !w.DeletingAt.IsZero() {
			continue
		}
		vm, disk, finished, err := s.k.Workers.Exists(ctx, w.ID)
		if err != nil {
			return err
		}
		if vm || disk {
			if !vm || !finished {
				// The API stopped, or failed, in between. It is made anew once all of it is gone.
				if err := s.k.Workers.Delete(ctx, w.ID); err != nil {
					return fmt.Errorf("delete the unfinished worker %s: %w", w.ID, err)
				}
			}
			continue
		}
		if err := s.createWorkerVM(ctx, k, w); err != nil {
			return fmt.Errorf("create worker %s: %w", w.ID, err)
		}
	}
	return nil
}

func (s *KubernetesSync) createWorkerVM(ctx context.Context, k domain.KubernetesCluster, w domain.KubernetesWorker) error {
	subnet, err := s.store.GetSubnet(ctx, k.ProjectID, k.SubnetID)
	if err != nil {
		return fmt.Errorf("read subnet: %w", err)
	}
	_, err = s.store.GetVPCDNS(ctx, k.NetworkID)
	if err != nil && !errors.Is(err, storepkg.ErrNotFound) {
		return fmt.Errorf("read vpc dns: %w", err)
	}
	hasDNS := err == nil
	token, caHash, err := s.k.Tenants.NewJoinToken(ctx, k.ID, w.ID)
	if err != nil {
		return tenantError(err)
	}
	return s.k.Workers.Create(ctx, kubevirt.KubernetesWorker{
		ID: w.ID, ClusterID: k.ID, ProjectID: k.ProjectID, Size: k.WorkerSize, Subnet: subnet, VPCDNS: hasDNS,
	}, kubevirt.KubernetesWorkerJoin{NodeName: w.ID, Version: w.Version, PrivateIP: k.PrivateIP, Token: token, CAHash: caHash})
}
