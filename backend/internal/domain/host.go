package domain

import "time"

// How a host is.
const (
	HostReady    = "Ready"
	HostNotReady = "NotReady" // it answers, but takes no work
	HostNoAnswer = "NoAnswer"
)

// Why a host runs no VMs.
const (
	HostCordoned       = "Cordoned"
	HostControlPlane   = "ControlPlane"
	HostNotVirtualized = "NotVirtualized" // KubeVirt does not work there
	HostNoKVM          = "NoKVM"          // it has no hardware virtualization
	HostTainted        = "Tainted"        // an administrator of the cluster keeps it for something else
	HostMemoryPressure = "MemoryPressure"
	HostDiskPressure   = "DiskPressure"
)

// HostSystemMemory is kept free of each host's memory for what the cluster itself runs there, which the API may not see.
const HostSystemMemory = int64(1) << 30

// Host is a server that VMs run on: a node of the cluster. Only admins may know of it.
type Host struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// HeardAt is when the host last said that it is there; nil when that is not known.
	HeardAt        *time.Time `json:"heardAt,omitempty"`
	Cordoned       bool       `json:"cordoned"`
	MemoryPressure bool       `json:"memoryPressure"`
	DiskPressure   bool       `json:"diskPressure"`
	// WhyNoVMs is why no VM can start there now: a status or one of the reasons above; empty when they can.
	WhyNoVMs string `json:"whyNoVms,omitempty"`
	Cores    int64  `json:"cores"`
	// MemoryBytes is what may be given out of the host's memory.
	MemoryBytes int64 `json:"memoryBytes"`
	// MemoryCapacity is all of the host's memory, and Address where it is reached inside the cluster.
	MemoryCapacity int64  `json:"-"`
	Address        string `json:"-"`
	OS             string `json:"os"`
	Version        string `json:"kubernetesVersion"`

	// Load is what is given out there; nil when it could not be read.
	Load *HostLoad `json:"load,omitempty"`
}

// HostLoad is what VMs and containers have been given on a host, whether they use it or not.
type HostLoad struct {
	VMs   int   `json:"vms"`
	VCPUs int64 `json:"vcpus"`
	// MemoryBytes is what the cluster keeps for them, with what running them takes.
	MemoryBytes int64 `json:"memoryBytes"`
}

// RunsVMs says whether a VM can start on the host now.
func (h Host) RunsVMs() bool { return h.WhyNoVMs == "" }

// FreeMemory is how much memory is left to give out on the host. It is 0 where no VM can start, and when what is given
// out is not known.
func (h Host) FreeMemory() int64 {
	if !h.RunsVMs() || h.Load == nil {
		return 0
	}
	return max(0, h.MemoryBytes-h.Load.MemoryBytes-HostSystemMemory)
}

// HostVM is a VM on a host, or a worker of a user's Kubernetes cluster.
type HostVM struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	// ClusterID is the Kubernetes cluster a worker is of, which then has its cluster's name.
	ClusterID   string `json:"clusterId,omitempty"`
	Status      string `json:"status"`
	VCPUs       int64  `json:"vcpus"`
	MemoryBytes int64  `json:"memoryBytes"`
	// Movable says whether the cluster can move it to another host while it runs.
	Movable bool `json:"movable"`
	// CreatedAt is when a VM was made, to tell it from a later one with its ID; nil for a worker.
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}
