package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// KubernetesControlPlanes runs the control planes of users' clusters.
type KubernetesControlPlanes interface {
	// Available says whether the cluster can run control planes.
	Available(ctx context.Context) (bool, error)
	Apply(ctx context.Context, cp domain.KubernetesControlPlane) error
	// State returns nil when there is no control plane, also once a deleted one has gone.
	State(ctx context.Context, id string) (*domain.KubernetesControlPlaneState, error)
	// Delete says whether all of it has gone; until then it is asked again.
	Delete(ctx context.Context, id string) (bool, error)
	// Maintenance is nil when no script works on the cluster. Meanwhile Apply, Delete and KeepStorage must not be called.
	Maintenance(ctx context.Context, id string) (*domain.KubernetesMaintenance, error)
	// KeepStorage says how full a cluster's storage is, and lets a full one that has room again take changes.
	KeepStorage(ctx context.Context, id string) (string, error)
	// CertificatesDue says by when the first of a cluster's certificates that nobody renews has to be renewed. It fails
	// with kubevirt.ErrNoKubeconfig for a cluster that is still being made.
	CertificatesDue(ctx context.Context, id string) (time.Time, error)
	// IssueKubeconfig returns a secret. It keeps the member's account if its UID is keep, and otherwise makes a new one.
	IssueKubeconfig(ctx context.Context, id, userID, keep string) (domain.KubernetesKubeconfig, error)
	// KeepAccess takes away the accounts of members with "" in known and those it does not know. Its answer counts also
	// with an error.
	KeepAccess(ctx context.Context, id string, known map[string]string) (domain.KubernetesAccessState, error)
}

// KubernetesTenants work inside users' clusters. Workers' IDs are the names of their nodes.
type KubernetesTenants interface {
	InstallNetwork(ctx context.Context, id string) error
	// Nodes says for those of names that are nodes whether they are ready.
	Nodes(ctx context.Context, id string, names []string) (map[string]bool, error)
	// NewJoinToken returns a secret and the hash of the cluster's CA. The token replaces earlier ones of the worker.
	NewJoinToken(ctx context.Context, id, worker string) (token, caHash string, err error)
	DeleteJoinTokens(ctx context.Context, id, worker string) error
	// Drain asks the pods of a node to leave and returns how many are still there.
	Drain(ctx context.Context, id, node string) (int, error)
	DeleteNode(ctx context.Context, id, node string) error
}

// KubernetesWorkers are the VMs of users' clusters.
type KubernetesWorkers interface {
	// ImageReady says whether VMs can be made; the first time it starts the download of their image.
	ImageReady(ctx context.Context) (bool, error)
	Create(ctx context.Context, w kubevirt.KubernetesWorker, join kubevirt.KubernetesWorkerJoin) error
	// Exists also says whether the making of the VM was finished. One that was not will never join.
	Exists(ctx context.Context, id string) (vm, disk, finished bool, err error)
	// WithoutRoom lists the VMs of a cluster that wait for room on a host.
	WithoutRoom(ctx context.Context, clusterID string) ([]string, error)
	// Delete asks for a VM and its disk to go. Exists says when they have.
	Delete(ctx context.Context, id string) error
}

// KubernetesLinks lead from an address in a VPC to a control plane.
type KubernetesLinks interface {
	ReserveSubnetIP(ctx context.Context, ovnVPCName string, subnet domain.Subnet, ip string) error
	ApplyKubernetesLink(ctx context.Context, link kubevirt.KubernetesLink) error
	// DeleteKubernetesLink returns once the pod is gone and the address free. It can be repeated.
	DeleteKubernetesLink(ctx context.Context, link kubevirt.KubernetesLink) error
}

type KubernetesStore interface {
	ListKubernetesClusters(ctx context.Context, projectID string) ([]domain.KubernetesCluster, error)
	ListAllKubernetesClusters(ctx context.Context) ([]domain.KubernetesCluster, error)
	GetKubernetesCluster(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error)
	CreateKubernetesCluster(ctx context.Context, projectID, privateIP string, limit int, in domain.KubernetesClusterInput) (domain.KubernetesCluster, error)
	UpgradeKubernetesCluster(ctx context.Context, projectID, id, from string, workers int, version string, versions []string) (domain.KubernetesCluster, error)
	// SetKubernetesWorkerCount fails, as an upgrade does, when the version or the number of workers is not what it was.
	SetKubernetesWorkerCount(ctx context.Context, projectID, id, from string, workers, count int) (domain.KubernetesCluster, error)
	// SetKubernetesWorkerReplacing fails so too, and for a worker that is not there to stay.
	SetKubernetesWorkerReplacing(ctx context.Context, read domain.KubernetesCluster, id string, replacing bool) (domain.KubernetesCluster, error)
	// MarkKubernetesClusterDeleting comes before DeleteKubernetesCluster, which only removes the record.
	MarkKubernetesClusterDeleting(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error)
	DeleteKubernetesCluster(ctx context.Context, id string) error

	// SetKubernetesNetwork records that the pod network was made in a cluster.
	SetKubernetesNetwork(ctx context.Context, id string) error
	// ChangeKubernetesWorkers records new workers and marks others as leaving. It fails, as an upgrade does, when the
	// version or the number of workers is not what it was in read.
	ChangeKubernetesWorkers(ctx context.Context, read domain.KubernetesCluster, add int, remove []string) (domain.KubernetesCluster, error)
	SetKubernetesWorkerNode(ctx context.Context, id string, joined, ready bool) error
	// DeleteKubernetesWorker only removes the record.
	DeleteKubernetesWorker(ctx context.Context, id string) error

	// ListKubernetesAccess returns who has or had an account in a cluster, and whether they still may.
	ListKubernetesAccess(ctx context.Context, clusterID string) ([]domain.KubernetesAccess, error)
	// StartKubernetesAccess comes before an account is made, and SetKubernetesAccess after. That fails with ErrNotFound
	// when the account in the row is not read any more.
	StartKubernetesAccess(ctx context.Context, clusterID, userID string) error
	SetKubernetesAccess(ctx context.Context, clusterID, userID, read, accountUID string, expires time.Time) error
	// ResetKubernetesAccess makes all accounts ones that have to go. The loop does it.
	ResetKubernetesAccess(ctx context.Context, clusterID string) error
	DeleteKubernetesAccess(ctx context.Context, clusterID, userID string) error
}

// Kubernetes is what users' clusters need. Without versions none can be made, and those there are stay.
type Kubernetes struct {
	Store         KubernetesStore
	ControlPlanes KubernetesControlPlanes
	Tenants       KubernetesTenants
	Workers       KubernetesWorkers
	Links         KubernetesLinks
	Versions      []string
	MaxClusters   int
}

var (
	errKubernetesUnavailable = &apiError{http.StatusConflict, "KUBERNETES_UNAVAILABLE", "this cluster does not run kubernetes clusters"}
	errKubernetesStatus      = &apiError{http.StatusBadGateway, "KUBERNETES_STATUS_UNAVAILABLE", "failed to read kubernetes clusters from the cluster"}
	errKubernetesFull        = &apiError{http.StatusConflict, "KUBERNETES_STORAGE_FULL", "the storage of the cluster is full"}
	errKubernetesSubnetSmall = &apiError{http.StatusConflict, "KUBERNETES_SUBNET_TOO_SMALL", "the subnet has too few free addresses for the workers"}
	errNoWorkerCount         = &apiError{http.StatusBadRequest, "INVALID_KUBERNETES_REQUEST", "workerCount is required"}
	errKubernetesProvision   = &apiError{http.StatusBadGateway, "KUBERNETES_PROVISION_FAILED", "failed to start the kubernetes cluster"}
)

func kubernetesError(action string, err error) *apiError {
	if quota := asQuotaError(err); quota != nil {
		return quota
	}
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		return &apiError{http.StatusNotFound, "KUBERNETES_CLUSTER_NOT_FOUND", "kubernetes cluster was not found"}
	case errors.Is(err, domain.ErrInvalidKubernetesCluster):
		return &apiError{http.StatusBadRequest, "INVALID_KUBERNETES_REQUEST", err.Error()}
	case errors.Is(err, storepkg.ErrMachineTypeNotFound):
		return &apiError{http.StatusBadRequest, "MACHINE_TYPE_NOT_FOUND", "machine type was not found"}
	case errors.Is(err, storepkg.ErrKubernetesSubnetPrivate):
		return &apiError{http.StatusBadRequest, "KUBERNETES_SUBNET_PRIVATE", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesNameTaken):
		return &apiError{http.StatusConflict, "KUBERNETES_NAME_TAKEN", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesDeleting):
		return &apiError{http.StatusConflict, "KUBERNETES_DELETING", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesChanged):
		return &apiError{http.StatusConflict, "KUBERNETES_NOT_RUNNING", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesWorkerNotFound):
		return &apiError{http.StatusNotFound, "KUBERNETES_WORKER_NOT_FOUND", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesWorkerLeaving), errors.Is(err, storepkg.ErrKubernetesWorkerCreating):
		return &apiError{http.StatusConflict, "KUBERNETES_WORKER_BUSY", err.Error()}
	case errors.Is(err, errSubnetAddresses):
		log.Print(err)
		return errKubernetesProvision
	case errors.Is(err, storepkg.ErrKubernetesLimit):
		return &apiError{http.StatusConflict, "KUBERNETES_LIMIT_REACHED", err.Error()}
	case errors.Is(err, kubevirt.ErrNoSubnetAddress):
		return &apiError{http.StatusConflict, "SUBNET_FULL", err.Error()}
	default:
		log.Printf("%s: %v", action, err)
		return &apiError{http.StatusInternalServerError, "KUBERNETES_FAILED", "the kubernetes request failed"}
	}
}

// kubernetesAvailable says whether clusters can be made. When the cluster cannot be asked it says no.
func kubernetesAvailable(ctx context.Context, deps Dependencies) bool {
	ok, err := readKubernetes(ctx, deps)
	if err != nil {
		log.Printf("look up kubernetes support: %v", err)
		return false
	}
	return ok
}

func readKubernetes(ctx context.Context, deps Dependencies) (bool, error) {
	if deps.VPCNetworkingUnavailable || deps.Kubernetes == nil || len(deps.Kubernetes.Versions) == 0 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	return deps.Kubernetes.ControlPlanes.Available(ctx)
}

// kubernetesVersions are the versions the console offers, newest first.
func kubernetesVersions(deps Dependencies) []string {
	if deps.Kubernetes == nil || deps.Kubernetes.Versions == nil {
		return []string{}
	}
	return deps.Kubernetes.Versions
}

// kubernetesRoutes serve users' clusters. They save what the user wants, and sync does the rest.
type kubernetesRoutes struct {
	deps  Dependencies
	store Store
	locks *vpcLocks
	k     *Kubernetes // nil when there are none
	sync  *KubernetesSync
}

func (s kubernetesRoutes) register(router chi.Router) {
	router.Route("/api/v1/projects/{projectID}/kubernetes-clusters", func(router chi.Router) {
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if s.k == nil {
					errKubernetesUnavailable.write(w)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		router.Get("/", s.list)
		router.Post("/", s.create)
		router.Get("/{clusterID}", s.get)
		router.Delete("/{clusterID}", s.delete)
		router.Put("/{clusterID}/version", s.setVersion)
		router.Put("/{clusterID}/worker-count", s.setWorkerCount)
		router.Post("/{clusterID}/workers/{workerID}/replace", s.replaceWorker)
		router.Delete("/{clusterID}/workers/{workerID}/replace", s.keepWorker)
		router.Post("/{clusterID}/kubeconfig", s.kubeconfig)
		router.Delete("/{clusterID}/kubeconfigs", s.resetKubeconfigs)
	})
}

// write answers with a cluster and its state.
func (s kubernetesRoutes) write(w http.ResponseWriter, r *http.Request, status int, k domain.KubernetesCluster) {
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	s.readState(ctx, &k)
	s.setKept(r, &k)
	s.explainWorkers(ctx, &k)
	s.setAccess(r, &k)
	writeJSON(w, status, map[string]any{"data": k})
}

// readState puts the cluster's state on it, or that it could not be read.
func (s kubernetesRoutes) readState(ctx context.Context, k *domain.KubernetesCluster) {
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		k.SetUnread()
		return
	}
	s.setState(k, state)
}

// explainWorkers says which workers are still being made for want of room. It is left out when that cannot be read.
func (s kubernetesRoutes) explainWorkers(ctx context.Context, k *domain.KubernetesCluster) {
	making := func(w domain.KubernetesWorker) bool { return w.Status == domain.KubernetesWorkerCreating }
	if !slices.ContainsFunc(k.Workers, making) {
		return
	}
	ids, err := s.k.Workers.WithoutRoom(ctx, k.ID)
	if err != nil {
		log.Print(err)
		return
	}
	for i := range k.Workers {
		if w := &k.Workers[i]; making(*w) && slices.Contains(ids, w.ID) {
			w.Reason = domain.KubernetesWorkerNoCapacity
		}
	}
}

// setState works out the status. A change that the control plane does not take would otherwise look as if it went on.
func (s kubernetesRoutes) setState(k *domain.KubernetesCluster, state *domain.KubernetesControlPlaneState) {
	k.SetState(state)
	if (k.Status == domain.KubernetesCreating || k.Status == domain.KubernetesUpgrading) && s.sync.isRefused(k.ID) {
		k.Status, k.Message = domain.KubernetesError, "the control plane could not be created or upgraded; it is tried again"
	}
	if k.Status == domain.KubernetesUpgrading || k.Status == domain.KubernetesRunning && len(k.Workers) < k.WorkerCount {
		k.WorkersWait = s.sync.imageWait()
	}
}

// setKept puts on a cluster what the loop keeps of it, which is there also while its state cannot be read.
func (s kubernetesRoutes) setKept(r *http.Request, k *domain.KubernetesCluster) {
	k.Maintenance = forReader(r, s.sync.heldBy(k.ID))
	if !k.Deleting {
		k.Storage = s.sync.storageOf(k.ID)
		s.sync.explainAlone(k)
		if byAdmin(r) {
			k.Certificates = s.sync.certificatesOf(k)
		}
	}
}

func (s kubernetesRoutes) list(w http.ResponseWriter, r *http.Request) {
	clusters, err := s.k.Store.ListKubernetesClusters(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		kubernetesError("list kubernetes clusters", err).write(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	readTogether(clusters, func(k *domain.KubernetesCluster) {
		s.readState(ctx, k)
		s.setKept(r, k)
	})
	// Last, as the list is fine without it.
	readTogether(clusters, func(k *domain.KubernetesCluster) {
		s.explainWorkers(ctx, k)
		s.setAccess(r, k)
	})
	writeJSON(w, http.StatusOK, map[string]any{"data": clusters})
}

func (s kubernetesRoutes) read(r *http.Request) (domain.KubernetesCluster, *apiError) {
	id := chi.URLParam(r, "clusterID")
	k, err := s.k.Store.GetKubernetesCluster(r.Context(), chi.URLParam(r, "projectID"), id)
	if err != nil {
		return k, kubernetesError("read kubernetes cluster "+id, err)
	}
	return k, nil
}

func (s kubernetesRoutes) get(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusOK, k)
}

func (s kubernetesRoutes) create(w http.ResponseWriter, r *http.Request) {
	if !kubernetesAvailable(r.Context(), s.deps) {
		errKubernetesUnavailable.write(w)
		return
	}
	var body struct {
		domain.KubernetesClusterInput
		WorkerCount *int `json:"workerCount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	// Left out, it must not mean none.
	if body.WorkerCount == nil {
		errNoWorkerCount.write(w)
		return
	}
	body.KubernetesClusterInput.WorkerCount = *body.WorkerCount
	request, err := domain.NormalizeKubernetesClusterInput(body.KubernetesClusterInput, s.k.Versions)
	if err != nil {
		kubernetesError("check kubernetes cluster", err).write(w)
		return
	}
	k, apiErr := s.createLocked(r, request)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.sync.wake()
	s.write(w, r, http.StatusCreated, k)
}

// createLocked saves a cluster and reserves its address under the lock of its VPC.
func (s kubernetesRoutes) createLocked(r *http.Request, request domain.KubernetesClusterInput) (domain.KubernetesCluster, *apiError) {
	none := domain.KubernetesCluster{}
	projectID := chi.URLParam(r, "projectID")
	readSubnet := func(ctx context.Context) (domain.Subnet, *apiError) {
		subnet, err := s.store.GetSubnet(ctx, projectID, request.SubnetID)
		if errors.Is(err, storepkg.ErrNotFound) {
			return subnet, errSubnetNotFound
		}
		if err != nil {
			return subnet, kubernetesError("read subnet "+request.SubnetID, err)
		}
		return subnet, nil
	}
	subnet, apiErr := readSubnet(r.Context())
	if apiErr != nil {
		return none, apiErr
	}
	unlock, err := s.locks.lock(r.Context(), vpcLock(subnet.NetworkID))
	if err != nil {
		return none, errNetworkBusy
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	// Read again under the lock: the subnet may have been deleted, or made again with another range.
	if subnet, apiErr = readSubnet(ctx); apiErr != nil {
		return none, apiErr
	}
	if apiErr := refuseUnusableSubnet(ctx, s.deps, subnet); apiErr != nil {
		return none, apiErr
	}
	network, err := s.store.GetNetwork(ctx, projectID, subnet.NetworkID)
	if err != nil {
		return none, kubernetesError("read network", fmt.Errorf("%s: %v", subnet.NetworkID, err))
	}
	privateIP, err := pickSubnetAddress(ctx, s.deps, s.store, subnet)
	if err != nil {
		return none, kubernetesError("pick an address in "+subnet.ID, err)
	}
	// Next to the workers there is the address of the API.
	if apiErr := s.checkAddresses(ctx, subnet, domain.KubernetesCluster{SubnetID: subnet.ID, WorkerCount: request.WorkerCount}, 1); apiErr != nil {
		return none, apiErr
	}
	k, err := s.k.Store.CreateKubernetesCluster(ctx, projectID, privateIP, s.k.MaxClusters, request)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, kubernetesError("create kubernetes cluster", err)
	}
	if err := s.k.Links.ReserveSubnetIP(ctx, network.OVNVPCName, subnet, privateIP); err != nil {
		log.Printf("reserve the address of kubernetes cluster %s: %v", k.ID, err)
		// The change may have used up its time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		if _, err := s.k.Store.MarkKubernetesClusterDeleting(ctx, projectID, k.ID); err != nil {
			log.Printf("roll back kubernetes cluster %s: %v", k.ID, err)
		}
		s.sync.wake()
		return none, errKubernetesProvision
	}
	return k, nil
}

// checkAddresses says whether a subnet has the addresses that the workers of its clusters will still take, with one of
// the clusters as it is to be, and some more. The VPC must be locked until that cluster is saved, or two of them could
// be promised the same addresses.
func (s kubernetesRoutes) checkAddresses(ctx context.Context, subnet domain.Subnet, changed domain.KubernetesCluster, more int) *apiError {
	used, holders, err := addressesAndHolders(ctx, s.deps, s.store, subnet)
	if err != nil {
		log.Printf("look for addresses in %s: %v", subnet.ID, err)
		return errKubernetesStatus
	}
	clusters, err := s.k.Store.ListKubernetesClusters(ctx, subnet.ProjectID)
	if err != nil {
		return kubernetesError("list kubernetes clusters", err)
	}
	// kube-ovn knows a VM by its own name, or by its pod's when it is told not to keep the addresses of VMs.
	hasAddress := func(worker string) bool {
		return slices.ContainsFunc(holders, func(h string) bool { return h == worker || strings.HasPrefix(h, "virt-launcher-"+worker+"-") })
	}
	n := more + changed.AddressesToCome(hasAddress)
	for _, k := range clusters {
		if k.SubnetID == subnet.ID && k.ID != changed.ID && !k.Deleting {
			n += k.AddressesToCome(hasAddress)
		}
	}
	if err := kubevirt.CheckSubnetIPs(subnet, used, n); errors.Is(err, kubevirt.ErrNoSubnetAddress) {
		return errKubernetesSubnetSmall
	} else if err != nil {
		log.Printf("look for addresses in %s: %v", subnet.ID, err)
		return errKubernetesStatus
	}
	return nil
}

// saveWithRoom saves a change of a cluster when its subnet has room for the cluster as it is to be. It holds the VPC's
// lock only for that, and reads the workers under it: some may have got an address while it waited.
func (s kubernetesRoutes) saveWithRoom(r *http.Request, k domain.KubernetesCluster, change func(k *domain.KubernetesCluster), save func(ctx context.Context) (domain.KubernetesCluster, error)) (domain.KubernetesCluster, *apiError) {
	none := domain.KubernetesCluster{}
	unlock, err := s.locks.lock(r.Context(), vpcLock(k.NetworkID))
	if err != nil {
		return none, errNetworkBusy
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	id := k.ID
	if k, err = s.k.Store.GetKubernetesCluster(ctx, k.ProjectID, id); err != nil {
		return none, kubernetesError("read kubernetes cluster "+id, err)
	}
	if !k.Deleting {
		subnet, err := s.store.GetSubnet(ctx, k.ProjectID, k.SubnetID)
		if err != nil {
			return none, kubernetesError("read subnet "+k.SubnetID, err)
		}
		change(&k)
		if apiErr := s.checkAddresses(ctx, subnet, k, 0); apiErr != nil {
			return none, apiErr
		}
	}
	if k, err = save(ctx); err != nil {
		return none, kubernetesError("change kubernetes cluster "+id, err)
	}
	return k, nil
}

// kubernetesMaintenance is told to whoever may not change a cluster meanwhile. Only an admin is told which script.
type kubernetesMaintenance domain.KubernetesMaintenance

func (m kubernetesMaintenance) String() string {
	since := m.Since.Format(time.RFC3339)
	if m.Script == "" {
		return "an administrator works on the cluster since " + since
	}
	return m.Script + " works on the cluster since " + since + "; if it is surely gone, see --unlock in deploy/dev/kamaji/README.md"
}

// checkMaintenance refuses while a script works on a cluster, and when that cannot be known. A script that starts right
// after it is safe too: the sync looks again before it changes anything.
func (s kubernetesRoutes) checkMaintenance(r *http.Request, id string) *apiError {
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	held, err := s.k.ControlPlanes.Maintenance(ctx, id)
	if err != nil {
		log.Print(err)
		return errKubernetesStatus
	}
	if held == nil {
		return nil
	}
	return &apiError{http.StatusConflict, "KUBERNETES_MAINTENANCE", kubernetesMaintenance(*forReader(r, held))}
}

func byAdmin(r *http.Request) bool {
	user, ok := CurrentUser(r.Context())
	return ok && user.IsAdmin()
}

// forReader leaves the script out for everybody but admins.
func forReader(r *http.Request, held *domain.KubernetesMaintenance) *domain.KubernetesMaintenance {
	if held != nil && !byAdmin(r) {
		held.Script = ""
	}
	return held
}

func (s kubernetesRoutes) setVersion(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if !k.Deleting {
		if apiErr := s.checkMaintenance(r, k.ID); apiErr != nil {
			apiErr.write(w)
			return
		}
	}
	// One step at a time: the control plane must have the version from before.
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		errKubernetesStatus.write(w)
		return
	}
	if k.SetState(state); !k.Deleting && k.Status != domain.KubernetesRunning {
		writeError(w, http.StatusConflict, "KUBERNETES_NOT_RUNNING", "the kubernetes cluster must be running to be upgraded")
		return
	}
	if !k.Deleting && s.sync.storageOf(k.ID) == domain.KubernetesStorageFull {
		errKubernetesFull.write(w)
		return
	}
	// One more worker for a while: without room for it the upgrade would wait for ever, and it cannot be stopped.
	saved, apiErr := s.saveWithRoom(r, k, func(k *domain.KubernetesCluster) { k.Version = request.Version },
		func(ctx context.Context) (domain.KubernetesCluster, error) {
			return s.k.Store.UpgradeKubernetesCluster(ctx, k.ProjectID, k.ID, k.Version, k.WorkerCount, request.Version, s.k.Versions)
		})
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.sync.setRefused(k.ID, false) // that was about the version before
	s.changed(w, r, "upgrade", saved, nil)
}

func (s kubernetesRoutes) setWorkerCount(w http.ResponseWriter, r *http.Request) {
	var request struct {
		WorkerCount *int `json:"workerCount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	// Left out, it must not mean none.
	if request.WorkerCount == nil {
		errNoWorkerCount.write(w)
		return
	}
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		errKubernetesStatus.write(w)
		return
	}
	k.SetState(state)
	if !k.Deleting && k.WorkerCountChange != domain.KubernetesCountAny &&
		(k.WorkerCountChange == domain.KubernetesCountNone || *request.WorkerCount > k.WorkerCount) {
		writeError(w, http.StatusConflict, "KUBERNETES_UPGRADING", "the number of workers cannot change during an upgrade")
		return
	}
	save := func(ctx context.Context) (domain.KubernetesCluster, error) {
		return s.k.Store.SetKubernetesWorkerCount(ctx, k.ProjectID, k.ID, k.Version, k.WorkerCount, *request.WorkerCount)
	}
	if !k.Deleting && *request.WorkerCount > k.WorkerCount && *request.WorkerCount <= domain.MaxKubernetesWorkers {
		saved, apiErr := s.saveWithRoom(r, k, func(k *domain.KubernetesCluster) { k.WorkerCount = *request.WorkerCount }, save)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		s.changed(w, r, "change the workers of", saved, nil)
		return
	}
	saved, err := save(r.Context())
	s.changed(w, r, "change the workers of", saved, err)
}

// replaceWorker asks for another worker in the place of one. No screen has it yet.
func (s kubernetesRoutes) replaceWorker(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		errKubernetesStatus.write(w)
		return
	}
	k.SetState(state)
	switch {
	case k.Deleting:
	case k.Upgrading(state): // which replaces them all
		writeError(w, http.StatusConflict, "KUBERNETES_UPGRADING", "a worker cannot be replaced during an upgrade")
		return
	case k.Status != domain.KubernetesRunning:
		writeError(w, http.StatusConflict, "KUBERNETES_NOT_RUNNING", "the kubernetes cluster must be running for a worker to be replaced")
		return
	case s.sync.storageOf(k.ID) == domain.KubernetesStorageFull:
		errKubernetesFull.write(w)
		return
	}
	id := chi.URLParam(r, "workerID")
	saved, apiErr := s.saveWithRoom(r, k, func(k *domain.KubernetesCluster) {
		k.Workers = slices.Clone(k.Workers)
		for i := range k.Workers {
			k.Workers[i].Replacing = k.Workers[i].Replacing || k.Workers[i].ID == id
		}
	}, func(ctx context.Context) (domain.KubernetesCluster, error) {
		return s.k.Store.SetKubernetesWorkerReplacing(ctx, k, id, true)
	})
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.changed(w, r, "replace a worker of", saved, nil)
}

// keepWorker takes that back while the worker is still there. The new one goes again if it has come.
func (s kubernetesRoutes) keepWorker(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	saved, err := s.k.Store.SetKubernetesWorkerReplacing(r.Context(), k, chi.URLParam(r, "workerID"), false)
	s.changed(w, r, "keep a worker of", saved, err)
}

func (s kubernetesRoutes) delete(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr == nil && !k.Deleting {
		apiErr = s.checkMaintenance(r, k.ID)
	}
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	k, err := s.k.Store.MarkKubernetesClusterDeleting(r.Context(), k.ProjectID, k.ID)
	s.changed(w, r, "delete", k, err)
}

func (s kubernetesRoutes) changed(w http.ResponseWriter, r *http.Request, what string, k domain.KubernetesCluster, err error) {
	if err != nil {
		kubernetesError(what+" kubernetes cluster "+chi.URLParam(r, "clusterID"), err).write(w)
		return
	}
	s.sync.wake()
	s.write(w, r, http.StatusAccepted, k)
}

// KubernetesSync brings users' clusters to what the database says.
type KubernetesSync struct {
	store    Store
	k        *Kubernetes
	locks    *vpcLocks
	failures failureLog
	woken    chan struct{}

	mu sync.Mutex
	// linked has the endpoint each cluster's link was last made for. It is empty after a start, so that every link
	// is written once then.
	linked map[string]string
	// refused has the clusters whose control plane could not be written the last time.
	refused map[string]bool
	// image is what all workers wait for; see WorkersWait.
	image string
	// storage has how full the clusters' storage is, of those where it is nearly or fully used up.
	storage map[string]string
	// storageAsked says when. Only the loop uses it.
	storageAsked map[string]time.Time
	// storageErr is what came of it. It counts until it is asked again. Only the loop uses it.
	storageErr map[string]error
	// seen has how the workers' nodes were.
	seen map[string]workerSeen
	// roundTook is how long the last round took.
	roundTook time.Duration
	// certificates has by when those that nobody renews have to be.
	certificates map[string]certificatesDue
	// certificatesLook is what came of the last look at them. Only the loop uses it.
	certificatesLook map[string]certificatesLook
	// held has the scripts that work on clusters.
	held map[string]domain.KubernetesMaintenance
	// stuck says until when a deleted cluster is left alone, as its pod did not go in time. Only the loop uses it.
	stuck      map[string]stuckDelete
	stuckPause time.Duration

	access *kubernetesAccess
}

// kubernetesStuckPause leaves the VPC to others between two waits for a pod on a dead node.
const kubernetesStuckPause = 30 * time.Second

func newKubernetesSync(store Store, k *Kubernetes, locks *vpcLocks) *KubernetesSync {
	return &KubernetesSync{store: store, k: k, locks: locks, failures: failureLog{"kubernetes sync", map[string]time.Time{}},
		woken: make(chan struct{}, 1), linked: map[string]string{}, refused: map[string]bool{},
		storage: map[string]string{}, storageAsked: map[string]time.Time{}, storageErr: map[string]error{}, held: map[string]domain.KubernetesMaintenance{},
		seen: map[string]workerSeen{}, certificates: map[string]certificatesDue{}, certificatesLook: map[string]certificatesLook{},
		stuck: map[string]stuckDelete{}, stuckPause: kubernetesStuckPause, access: newKubernetesAccess(k, locks)}
}

type stuckDelete struct {
	until time.Time
	err   error
}

// wake starts a round soon.
func (s *KubernetesSync) wake() {
	select {
	case s.woken <- struct{}{}:
	default:
	}
}

// Run looks at all clusters at every interval, and when woken, until ctx ends.
func (s *KubernetesSync) Run(ctx context.Context, every time.Duration) {
	if s.k == nil {
		return
	}
	go s.access.run(ctx, kubernetesAccessInterval) // which catches its own panics
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.woken:
		}
	}
}

// round takes a step for every cluster. One that fails does not stop the others.
func (s *KubernetesSync) round(ctx context.Context) {
	began := time.Now()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.roundTook = time.Since(began)
	}()
	failures := map[string]error{}
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	clusters, err := s.k.Store.ListAllKubernetesClusters(listCtx)
	cancel()
	if err != nil {
		failures["read clusters"] = err
	} else {
		s.forgetWorkers(clusters)
	}
	for _, k := range clusters {
		if err := s.step(ctx, k); err != nil {
			failures["cluster "+k.ID] = err
		}
	}
	s.failures.log(failures)
}

// step does what a cluster needs next: first its control plane, then its workers.
func (s *KubernetesSync) step(ctx context.Context, listed domain.KubernetesCluster) (err error) {
	defer crash.Into(&err, "kubernetes cluster "+listed.ID)
	lateErr := errors.Join(s.removeLateWorkers(ctx, listed), s.lookAtCertificates(ctx, listed))
	k, state, err := s.controlPlane(ctx, listed)
	lateErr = errors.Join(lateErr, s.oldLock(listed.ID))
	if err != nil || state == nil {
		return errors.Join(lateErr, err)
	}
	// Also while the control plane is down: a full storage can be why.
	storageErr := s.keepStorage(ctx, k.ID)
	if !state.Ready {
		if state.Version == "" {
			storageErr = nil // it was only just made
		}
		if state.Version != "" {
			err = workersUnseen(k, "the control plane is not ready")
		}
		return errors.Join(lateErr, storageErr, err)
	}
	// A cluster that is full takes no word from its nodes either, so they all look broken, and no new one can join.
	if s.storageOf(k.ID) != domain.KubernetesStorageFull {
		err = s.workers(ctx, k, state.Version)
	} else {
		err = workersUnseen(k, "the storage is full")
	}
	return errors.Join(lateErr, storageErr, err)
}

// workersUnseen puts on the list of what would be done that it lacks what a cluster's workers would need. They are
// looked at once the cluster works again, which its users may never let it, so that does not keep the list from being
// complete.
func workersUnseen(k domain.KubernetesCluster, why string) error {
	if !readonly.On() || k.WorkerCount == 0 && len(k.Workers) == 0 {
		return nil
	}
	return readonly.Impossible(errors.New("workers were not looked at: " + why))
}

// kubernetesStorageInterval is how often a cluster's storage is looked at.
const kubernetesStorageInterval = 30 * time.Second

// kubernetesStorageTimeout is short as all clusters wait meanwhile. etcd finishes what it has begun all the same.
const kubernetesStorageTimeout = 5 * time.Second

// kubernetesMaintenanceTime is longer than a script takes. A lock older than that is logged, as it may have been left.
const kubernetesMaintenanceTime = 2 * time.Hour

func (s *KubernetesSync) oldLock(id string) error {
	held := s.heldBy(id)
	// What the script holds up is in no list of what would be done.
	if held == nil || time.Since(held.Since) <= kubernetesMaintenanceTime && !readonly.On() {
		return nil
	}
	return fmt.Errorf("locked by %s since %s", held.Script, held.Since.Format(time.RFC3339))
}

func (s *KubernetesSync) heldBy(id string) *domain.KubernetesMaintenance {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.held[id]; ok {
		return &held
	}
	return nil
}

func (s *KubernetesSync) setHeld(id string, held *domain.KubernetesMaintenance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held == nil {
		delete(s.held, id)
	} else {
		s.held[id] = *held
	}
}

func (s *KubernetesSync) keepStorage(ctx context.Context, id string) error {
	if time.Since(s.storageAsked[id]) < kubernetesStorageInterval {
		return s.storageErr[id]
	}
	s.storageAsked[id] = time.Now()
	err := s.askStorage(ctx, id)
	s.storageErr[id] = err
	return err
}

func (s *KubernetesSync) askStorage(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, kubernetesStorageTimeout)
	defer cancel()
	if held, err := s.k.ControlPlanes.Maintenance(ctx, id); err != nil {
		return err
	} else if held != nil {
		return nil
	}
	storage, err := s.k.ControlPlanes.KeepStorage(ctx, id)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	s.setStorage(id, storage)
	return nil
}

func (s *KubernetesSync) storageOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storage[id]
}

func (s *KubernetesSync) setStorage(id, storage string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if storage == "" {
		delete(s.storage, id)
	} else {
		s.storage[id] = storage
	}
}

// controlPlane brings a cluster's control plane and the way to it up to date, reading the cluster again under the
// lock of its VPC first. It returns no state for a cluster that goes.
func (s *KubernetesSync) controlPlane(ctx context.Context, listed domain.KubernetesCluster) (domain.KubernetesCluster, *domain.KubernetesControlPlaneState, error) {
	none := domain.KubernetesCluster{}
	if stuck := s.stuck[listed.ID]; time.Now().Before(stuck.until) {
		return none, nil, stuck.err // it still fails
	}
	delete(s.stuck, listed.ID)
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.locks.lock(waitCtx, vpcLock(listed.NetworkID))
	if err != nil {
		return none, nil, fmt.Errorf("wait for the vpc: %w", err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	k, err := s.k.Store.GetKubernetesCluster(ctx, listed.ProjectID, listed.ID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, nil, nil
	}
	if err != nil {
		return none, nil, err
	}
	// What was asked for just before a script took its lock waits until that is done.
	held, lockErr := s.k.ControlPlanes.Maintenance(ctx, k.ID)
	if lockErr != nil && readonly.On() {
		return none, nil, lockErr // what would be changed is not known
	}
	mayChange := held == nil && lockErr == nil
	if lockErr == nil {
		s.setHeld(k.ID, held)
	}
	if k.Deleting {
		if !mayChange {
			return none, nil, lockErr
		}
		ctx, cancel := context.WithTimeout(ctx, syncDeleteTimeout)
		defer cancel()
		err := s.remove(ctx, k)
		if errors.Is(err, context.DeadlineExceeded) {
			s.stuck[k.ID] = stuckDelete{time.Now().Add(s.stuckPause), err}
		}
		return none, nil, err
	}
	if mayChange {
		err = s.k.ControlPlanes.Apply(ctx, domain.KubernetesControlPlane{
			ID: k.ID, ProjectID: k.ProjectID, Version: k.Version, PrivateIP: k.PrivateIP, Replicas: 1,
		})
	}
	if errors.Is(err, kubevirt.ErrControlPlaneStorageStarting) {
		s.setRefused(k.ID, false)
		return k, nil, nil
	}
	// Not being able to read it says nothing about the change.
	if mayChange && (err == nil || errors.Is(err, kubevirt.ErrControlPlaneRefused)) {
		s.setRefused(k.ID, err != nil)
	}
	if err != nil {
		return none, nil, err
	}
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		return none, nil, err
	}
	if state == nil && lockErr != nil {
		return none, nil, lockErr // it cannot be made; the workers of one that is there go on
	}
	if state == nil || state.Endpoint == "" || s.linkedTo(k.ID) == state.Endpoint {
		return k, state, nil
	}
	link, err := s.link(ctx, k)
	if err != nil {
		return none, nil, err
	}
	link.Endpoint = state.Endpoint
	if err := s.k.Links.ApplyKubernetesLink(ctx, link); err != nil {
		return none, nil, fmt.Errorf("link: %w", err)
	}
	s.setLinked(k.ID, state.Endpoint)
	return k, state, nil
}

func (s *KubernetesSync) isRefused(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[id]
}

func (s *KubernetesSync) setRefused(id string, refused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if refused {
		s.refused[id] = true
	} else {
		delete(s.refused, id)
	}
}

func (s *KubernetesSync) setImage(ready bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case ready:
		s.image = ""
	case errors.Is(err, kubevirt.ErrWorkerImageLate):
		s.image = domain.KubernetesWaitImageFailed
	case err == nil:
		s.image = domain.KubernetesWaitImage
	}
}

func (s *KubernetesSync) imageWait() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.image
}

func (s *KubernetesSync) linkedTo(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linked[id]
}

func (s *KubernetesSync) setLinked(id, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if endpoint == "" {
		delete(s.linked, id)
		return
	}
	s.linked[id] = endpoint
}

func (s *KubernetesSync) link(ctx context.Context, k domain.KubernetesCluster) (kubevirt.KubernetesLink, error) {
	subnet, err := s.store.GetSubnet(ctx, k.ProjectID, k.SubnetID)
	if err != nil {
		return kubevirt.KubernetesLink{}, fmt.Errorf("read subnet: %w", err)
	}
	network, err := s.store.GetNetwork(ctx, k.ProjectID, k.NetworkID)
	if err != nil {
		return kubevirt.KubernetesLink{}, fmt.Errorf("read network: %w", err)
	}
	return kubevirt.KubernetesLink{ClusterID: k.ID, ProjectID: k.ProjectID, OVNVPCName: network.OVNVPCName, Subnet: subnet, PrivateIP: k.PrivateIP}, nil
}

// remove takes a cluster out of the VPC and then away, with its data. The record goes in the same step as the
// address, so that nothing reserves the address again in between.
func (s *KubernetesSync) remove(ctx context.Context, k domain.KubernetesCluster) error {
	link, err := s.link(ctx, k)
	if err != nil {
		return err
	}
	s.setLinked(k.ID, "")
	s.setRefused(k.ID, false)
	if gone, err := s.removeWorkers(ctx, k); err != nil || !gone {
		return err
	}
	if err := s.k.Links.DeleteKubernetesLink(ctx, link); err != nil {
		return fmt.Errorf("delete link: %w", err)
	}
	if gone, err := s.k.ControlPlanes.Delete(ctx, k.ID); err != nil || !gone {
		return err // the next round looks again
	}
	s.setStorage(k.ID, "")
	delete(s.storageAsked, k.ID)
	delete(s.storageErr, k.ID)
	delete(s.certificatesLook, k.ID)
	s.mu.Lock()
	delete(s.certificates, k.ID)
	s.mu.Unlock()
	if err := s.k.Store.DeleteKubernetesCluster(ctx, k.ID); err != nil {
		return fmt.Errorf("delete record: %w", err)
	}
	return nil
}
