package domain

import (
	"errors"
	"fmt"
	"slices"
)

// QuotaResource is something of a project that admins can limit.
type QuotaResource string

const (
	QuotaCPUMillis          QuotaResource = "cpuMillis"
	QuotaMemoryBytes        QuotaResource = "memoryBytes"
	QuotaDiskBytes          QuotaResource = "diskBytes"
	QuotaVMs                QuotaResource = "vms"
	QuotaContainers         QuotaResource = "containers"
	QuotaKubernetesClusters QuotaResource = "kubernetesClusters"
	QuotaKubernetesWorkers  QuotaResource = "kubernetesWorkers"
	QuotaSnapshots          QuotaResource = "snapshots"
	QuotaSnapshotBytes      QuotaResource = "snapshotBytes"
	QuotaImageBytes         QuotaResource = "imageBytes"
	QuotaFloatingIPs        QuotaResource = "floatingIps"
	QuotaBackups            QuotaResource = "backups"
	QuotaBackupBytes        QuotaResource = "backupBytes"
)

// QuotaResources are all of them, in the order they are told in.
var QuotaResources = []QuotaResource{QuotaCPUMillis, QuotaMemoryBytes, QuotaDiskBytes, QuotaVMs, QuotaContainers,
	QuotaKubernetesClusters, QuotaKubernetesWorkers, QuotaSnapshots, QuotaSnapshotBytes, QuotaImageBytes, QuotaFloatingIPs,
	QuotaBackups, QuotaBackupBytes}

// ProjectAmounts is how much of each a project has, or in a quota may have. A quota has no limit for what it leaves out.
type ProjectAmounts map[QuotaResource]int64

// maxQuota is the largest number that JavaScript keeps exact.
const maxQuota = 1<<53 - 1

var ErrInvalidQuota = errors.New("invalid quota")

// NewProjectQuota checks limits as an admin sent them. nil is no limit, as is leaving one out.
func NewProjectQuota(limits map[QuotaResource]*int64) (ProjectAmounts, error) {
	quota := ProjectAmounts{}
	for resource, limit := range limits {
		if !slices.Contains(QuotaResources, resource) {
			return nil, fmt.Errorf("%w: there is no limit for %q", ErrInvalidQuota, resource)
		}
		if limit == nil {
			continue
		}
		if *limit < 0 || *limit > maxQuota {
			return nil, fmt.Errorf("%w: %s must be 0 to %d, or null for no limit", ErrInvalidQuota, resource, int64(maxQuota))
		}
		quota[resource] = *limit
	}
	return quota, nil
}

// QuotaExcess is one limit that a request would go over.
type QuotaExcess struct {
	Resource  QuotaResource `json:"resource"`
	Requested int64         `json:"requested"`
	Used      int64         `json:"used"`
	Limit     int64         `json:"limit"`
}

// Excess says which limits of the quota going from one usage to another breaks. Only what grows counts, so a project
// that is over a limit already can still change and lose things, and make what that limit is not about.
func (quota ProjectAmounts) Excess(before, after ProjectAmounts) []QuotaExcess {
	var over []QuotaExcess
	for _, r := range QuotaResources {
		if limit, ok := quota[r]; ok && after[r] > before[r] && after[r] > limit {
			over = append(over, QuotaExcess{r, after[r] - before[r], before[r], limit})
		}
	}
	return over
}

// ProjectUsage is what a project has and may have.
type ProjectUsage struct {
	Usage ProjectAmounts `json:"usage"`
	Quota ProjectAmounts `json:"quota"`
}
