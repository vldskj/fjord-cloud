package domain

import (
	"errors"
	"time"
)

// SecurityGroup is a set of allow rules for VMs on the subnets of one VPC. It stays in that VPC: rules that
// name a group match its VMs by IP address, and addresses repeat across VPCs.
type SecurityGroup struct {
	ID                string    `json:"id"`
	ProjectID         string    `json:"projectId"`
	NetworkID         string    `json:"networkId"`
	NetworkName       string    `json:"networkName"`
	Name              string    `json:"name"`
	Description       string    `json:"description"`
	IsDefault         bool      `json:"isDefault"`
	OVNName           string    `json:"-"`
	InboundRuleCount  int       `json:"inboundRuleCount"`
	OutboundRuleCount int       `json:"outboundRuleCount"`
	VMCount           int       `json:"vmCount"`
	ContainerCount    int       `json:"containerCount"`
	CreatedAt         time.Time `json:"createdAt"`
	// OfLoadBalancer is set for the group Fjord Cloud makes for a load balancer.
	OfLoadBalancer bool `json:"-"`
}

// SecurityGroupDetail is a group with its rules, all that is needed to write it to the cluster.
type SecurityGroupDetail struct {
	SecurityGroup
	Rules []SecurityGroupRule `json:"rules"`
}

// TwinGroup names the twin of a group in the cluster. A port has both, with the same rules, and they are written one
// after the other: the network takes a group's rules away for a moment when it is written, and the other half then
// still allows what both the old and the new rules do.
func TwinGroup(ovnName string) string { return ovnName + "-b" }

// Twin is the group's other half in the cluster.
func (g SecurityGroupDetail) Twin() SecurityGroupDetail {
	g.OVNName = TwinGroup(g.OVNName)
	return g
}

// GroupsInCluster names the groups that a port with groups has in the cluster.
func GroupsInCluster(groups []SecurityGroupRef) []string {
	names := make([]string, 0, 2*len(groups)+2)
	for _, g := range groups {
		names = append(names, g.OVNName, TwinGroup(g.OVNName))
	}
	return names
}

var (
	// ErrSecurityGroupPending says that a group is written, or half of it, but the network is not done with it. The sync
	// loop does what is left.
	ErrSecurityGroupPending = errors.New("the network has not taken the rules over yet")
	// ErrSecurityGroupHalfWritten says that a group's twin has the new rules and the group itself does not.
	ErrSecurityGroupHalfWritten = errors.New("only half of the group is written")
)

// SecurityGroupRule allows traffic in one direction. Its peer is either a CIDR or a group in the same VPC.
type SecurityGroupRule struct {
	ID        string `json:"id"`
	Direction string `json:"direction"` // inbound | outbound
	Protocol  string `json:"protocol"`  // tcp | udp | icmp | all
	// PortMin and PortMax are set for tcp and udp only.
	PortMin         *int    `json:"portMin"`
	PortMax         *int    `json:"portMax"`
	RemoteCIDR      *string `json:"remoteCidr"`
	RemoteGroupID   *string `json:"remoteGroupId"`
	RemoteGroupName *string `json:"remoteGroupName"`
	// RemoteGroupOVNName is the peer group's name in the cluster.
	RemoteGroupOVNName string    `json:"-"`
	Description        string    `json:"description"`
	CreatedAt          time.Time `json:"createdAt"`
}

type SecurityGroupRuleInput struct {
	Direction     string  `json:"direction"`
	Protocol      string  `json:"protocol"`
	PortMin       *int    `json:"portMin"`
	PortMax       *int    `json:"portMax"`
	RemoteCIDR    *string `json:"remoteCidr"`
	RemoteGroupID *string `json:"remoteGroupId"`
	Description   string  `json:"description"`
}

// SecurityGroupRef names a group attached to a VM.
type SecurityGroupRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OVNName string `json:"-"`
}

// VMSecurityGroups is what groups the database has for a VM or Kubernetes worker on a VPC subnet.
type VMSecurityGroups struct {
	VM     VirtualMachine // with ID and ProjectID
	Subnet Subnet         // with ID, NetworkID and NADName
	Groups []SecurityGroupRef
	Worker bool // a worker never has groups of its user
}

// SecurityGroupDrift names the groups, by OVN name, and the VMs, by ID, that are not in the cluster as in the database.
type SecurityGroupDrift struct {
	Groups, VMs map[string]bool
	// Pending names what is written as it should be, but that the network has not taken over yet, the network guard's
	// groups included, and the ports that wait for one of them.
	Pending []string
}

// SecurityGroupVM is a VM or container a group is attached to.
type SecurityGroupVM struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	SubnetID   string `json:"subnetId"`
	SubnetName string `json:"subnetName"`
	// PrivateIP is empty while the VM is off or its address cannot be read.
	PrivateIP      string             `json:"privateIp"`
	SecurityGroups []SecurityGroupRef `json:"securityGroups"`
}
