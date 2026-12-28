package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	KubernetesCreating  = "Creating"
	KubernetesRunning   = "Running"
	KubernetesUpgrading = "Upgrading"
	KubernetesError     = "Error"
	KubernetesDeleting  = "Deleting"
)

const (
	// Pods and services of every cluster. A VPC only takes private ranges, so these never overlap it.
	KubernetesPodCIDR     = "100.112.0.0/16"
	KubernetesServiceCIDR = "100.113.0.0/16"

	// MaxKubernetesWorkers is what KubernetesPodCIDR has room for: every node takes a /24 of it, and an upgrade needs
	// one node more for a while.
	MaxKubernetesWorkers = 255

	// A smaller worker does not hold what Kubernetes itself runs.
	MinKubernetesWorkerCPU         = 2
	MinKubernetesWorkerMemoryBytes = int64(2) << 30
	MinKubernetesWorkerDiskBytes   = int64(20) << 30
)

// ErrInvalidKubernetesCluster is returned for a malformed cluster; the wrapping error says what is wrong.
var ErrInvalidKubernetesCluster = errors.New("invalid kubernetes cluster")

// KubernetesClusterInput is a cluster as a caller describes it.
type KubernetesClusterInput struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	SubnetID      string `json:"subnetId"`
	MachineTypeID string `json:"machineTypeId"`
	WorkerCount   int    `json:"workerCount"`
}

// KubernetesControlPlane is what the cluster has to know to run a user cluster's control plane.
type KubernetesControlPlane struct {
	ID        string
	ProjectID string
	Version   string
	// PrivateIP is the address in the VPC at which workers and users reach the API.
	PrivateIP string
	Replicas  int
}

// KubernetesControlPlaneState is how a control plane is doing.
type KubernetesControlPlaneState struct {
	// Ready says that the API can be used, also during an upgrade.
	Ready bool
	// Version is the one that runs, empty until the first is up.
	Version string
	// Endpoint is the API's address in the cluster network, empty until it is known. It is not for users.
	Endpoint string
	// Terminating is set while a deleted control plane has not gone yet.
	Terminating bool
	// Message is the cluster's own wording while it is not ready.
	Message string
}

var (
	kubernetesClusterName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	kubernetesVersion     = regexp.MustCompile(`^v1\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})$`)
)

// NormalizeKubernetesClusterInput checks a new cluster against the versions on offer.
func NormalizeKubernetesClusterInput(in KubernetesClusterInput, versions []string) (KubernetesClusterInput, error) {
	invalid := func(format string, args ...any) (KubernetesClusterInput, error) {
		return KubernetesClusterInput{}, fmt.Errorf("%w: %s", ErrInvalidKubernetesCluster, fmt.Sprintf(format, args...))
	}
	in.Name = strings.TrimSpace(in.Name)
	if !kubernetesClusterName.MatchString(in.Name) {
		return invalid("name must be 1 to 40 lowercase letters, digits and hyphens, start with a letter and not end with a hyphen")
	}
	if !slices.Contains(versions, in.Version) {
		return invalid("version must be one of %s", strings.Join(versions, ", "))
	}
	if in.SubnetID == "" || in.MachineTypeID == "" {
		return invalid("subnetId and machineTypeId are required")
	}
	if err := CheckKubernetesWorkerCount(in.WorkerCount); err != nil {
		return KubernetesClusterInput{}, err
	}
	return in, nil
}

// CheckKubernetesWorkerCount says what is wrong with a number of workers.
func CheckKubernetesWorkerCount(count int) error {
	if count < 0 || count > MaxKubernetesWorkers {
		return fmt.Errorf("%w: workerCount must be between 0 and %d", ErrInvalidKubernetesCluster, MaxKubernetesWorkers)
	}
	return nil
}

// CheckKubernetesUpgrade says what is wrong with going from one version to another: Kubernetes goes up only, and
// one minor version at a time.
func CheckKubernetesUpgrade(from, to string, versions []string) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidKubernetesCluster, fmt.Sprintf(format, args...))
	}
	if !slices.Contains(versions, to) {
		return invalid("version must be one of %s", strings.Join(versions, ", "))
	}
	fromMinor, fromPatch, ok := parseKubernetesVersion(from)
	toMinor, toPatch, okTo := parseKubernetesVersion(to)
	if !ok || !okTo {
		return invalid("cannot compare versions %q and %q", from, to)
	}
	switch {
	case toMinor < fromMinor, toMinor == fromMinor && toPatch <= fromPatch:
		return invalid("%s is not newer than %s", to, from)
	case toMinor > fromMinor+1:
		return invalid("%s is more than one minor version above %s", to, from)
	}
	return nil
}

// ParseKubernetesVersions reads a comma-separated list of versions and returns them newest first.
func ParseKubernetesVersions(list string) ([]string, error) {
	versions := []string{}
	for _, v := range strings.Split(list, ",") {
		if v = strings.TrimSpace(v); v == "" || slices.Contains(versions, v) {
			continue
		}
		if !kubernetesVersion.MatchString(v) {
			return nil, fmt.Errorf("kubernetes version %q is not like v1.37.0", v)
		}
		versions = append(versions, v)
	}
	slices.SortFunc(versions, func(a, b string) int {
		aMinor, aPatch, _ := parseKubernetesVersion(a)
		bMinor, bPatch, _ := parseKubernetesVersion(b)
		if aMinor != bMinor {
			return bMinor - aMinor
		}
		return bPatch - aPatch
	})
	return versions, nil
}

func parseKubernetesVersion(v string) (minor, patch int, ok bool) {
	parts := kubernetesVersion.FindStringSubmatch(v)
	if parts == nil {
		return 0, 0, false
	}
	minor, _ = strconv.Atoi(parts[1])
	patch, _ = strconv.Atoi(parts[2])
	return minor, patch, true
}

// KubernetesCertificateNotice is how long before they have to be renewed the certificates that nobody renews are told of.
const KubernetesCertificateNotice = 365 * 24 * time.Hour

// KubernetesCertificates says by when the first of a cluster's certificates that nobody renews has to be renewed: soon,
// or, when it is null, at a time that is not known.
type KubernetesCertificates struct {
	RenewBy *time.Time `json:"renewBy"`
}

// KubernetesCluster is a user's cluster. It keeps the address of its API until it is deleted.
type KubernetesCluster struct {
	ID          string `json:"id"`
	ProjectID   string `json:"projectId"`
	NetworkID   string `json:"networkId"`
	NetworkName string `json:"networkName"`
	SubnetID    string `json:"subnetId"`
	SubnetName  string `json:"subnetName"`
	Name        string `json:"name"`
	// Version is the one the user wants. RunningVersion is that of the control plane, empty until it is up.
	Version        string `json:"version"`
	RunningVersion string `json:"runningVersion"`
	// PrivateIP is the address of the API in the VPC.
	PrivateIP string `json:"privateIp"`
	// The workers' machine type, with the size it had when the cluster was made.
	MachineTypeID string      `json:"machineTypeId"`
	WorkerSize    MachineSize `json:"workerSize"`
	WorkerCount   int         `json:"workerCount"`
	// WorkerCountChange says how the count can change now: any, fewer or none.
	WorkerCountChange string `json:"workerCountChange"`
	// WorkersWait says why no worker is made: IMAGE while their image is downloaded, IMAGE_FAILED when that takes too
	// long, or empty.
	WorkersWait string `json:"workersWait"`
	// Storage says that what users keep in the cluster's API has nearly or fully used up its room: HIGH, FULL or empty.
	Storage string `json:"storage"`
	// Maintenance is set while an administrator's script works on the cluster. Upgrades and deletions wait for its end.
	Maintenance *KubernetesMaintenance `json:"maintenance,omitempty"`
	// Certificates is only for administrators, and only set when they have to know.
	Certificates *KubernetesCertificates `json:"certificates,omitempty"`
	// Access is left out when it could not be read.
	Access *KubernetesClusterAccess `json:"access"`
	// Workers are those there are, also ones that come or go.
	Workers []KubernetesWorker `json:"workers"`
	Status  string             `json:"status"`
	// Message is the cluster's own wording in status Error.
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"createdAt"`
	// StateUnread says that the control plane's state could not be read: what only it knows is left out.
	StateUnread bool `json:"stateUnread,omitempty"`

	// HasNetwork says that the pod network was made once. After that it is the users'.
	HasNetwork bool `json:"-"`
	// UpgradedAt is when the last upgrade was asked for; zero before the first.
	UpgradedAt time.Time `json:"-"`
	// Deleting is set once deleting was requested. Such a cluster cannot be changed any more.
	Deleting bool `json:"-"`
}

// Upgrading says whether the cluster is on its way to its version, with the control plane or with the workers.
func (c *KubernetesCluster) Upgrading(state *KubernetesControlPlaneState) bool {
	return state != nil && state.Version != "" && (state.Version != c.Version ||
		slices.ContainsFunc(c.Workers, func(w KubernetesWorker) bool { return w.DeletingAt.IsZero() && w.Version != c.Version }))
}

// workerCountChange says how the number of workers can change. An upgrade keeps it as it is, but one that is stuck
// for want of room may go on with fewer: it cannot be stopped, so nothing else would end it.
func (c *KubernetesCluster) workerCountChange(state *KubernetesControlPlaneState, now time.Time) string {
	switch {
	case c.Deleting:
		return KubernetesCountNone
	case !c.Upgrading(state):
		return KubernetesCountAny
	case state.Version != c.Version:
		return KubernetesCountNone // the workers' turn has not come
	}
	progress := c.UpgradedAt
	for _, w := range c.Workers {
		if w.Version == c.Version && w.healthy() && w.CreatedAt.After(progress) {
			progress = w.CreatedAt
		}
	}
	if now.Sub(progress) > kubernetesUpgradeStuck {
		return KubernetesCountFewer
	}
	return KubernetesCountNone
}

// SetState works out the status from the control plane, nil when there is none.
func (c *KubernetesCluster) SetState(state *KubernetesControlPlaneState) {
	c.Status, c.RunningVersion, c.Message = KubernetesCreating, "", ""
	c.WorkerCountChange = c.workerCountChange(state, time.Now())
	if state != nil {
		c.RunningVersion = state.Version
	}
	switch {
	case c.Deleting:
		c.Status = KubernetesDeleting
	case state == nil || state.Version == "":
	case !state.Ready:
		c.Status, c.Message = KubernetesError, state.Message
	case c.Upgrading(state):
		c.Status = KubernetesUpgrading
	default:
		c.Status = KubernetesRunning
	}
}

// SetUnread stands in for SetState when the control plane's state could not be read. No control plane would mean that it
// is being made. The number of workers does not change until it is known whether an upgrade is on its way.
func (c *KubernetesCluster) SetUnread() {
	if c.SetState(nil); c.Status != KubernetesDeleting {
		c.Status = StatusUnknown
	}
	c.WorkerCountChange, c.StateUnread = KubernetesCountNone, true
}

// CheckKubernetesWorkerSize says what is wrong with a machine type for workers.
func CheckKubernetesWorkerSize(size MachineSize) error {
	if size.CPU < MinKubernetesWorkerCPU || size.MemoryBytes < MinKubernetesWorkerMemoryBytes || size.RootDiskBytes < MinKubernetesWorkerDiskBytes {
		return fmt.Errorf("%w: workers need at least %d vCPU, %d GB of memory and a %d GB disk", ErrInvalidKubernetesCluster,
			MinKubernetesWorkerCPU, MinKubernetesWorkerMemoryBytes>>30, MinKubernetesWorkerDiskBytes>>30)
	}
	return nil
}

// KubernetesMaintenance is an administrator's script at work on a cluster's data.
type KubernetesMaintenance struct {
	Script string    `json:"script,omitempty"`
	Since  time.Time `json:"since"`
}
