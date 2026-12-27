package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// apiError is a failure to answer with: the HTTP status and the error code and message of writeError.
type apiError struct {
	status  int
	code    string
	message any // text, or the *store.QuotaError that it is about
}

func (e *apiError) write(w http.ResponseWriter) {
	if quota, ok := e.message.(*storepkg.QuotaError); ok {
		writeQuotaError(w, quota)
		return
	}
	if maintenance, ok := e.message.(kubernetesMaintenance); ok {
		writeJSON(w, e.status, map[string]any{"error": map[string]any{"code": e.code, "message": maintenance.String(), "maintenance": maintenance}})
		return
	}
	writeError(w, e.status, e.code, fmt.Sprint(e.message))
}

// subnetRequest is one subnet to create, on its own or as part of a new VPC.
type subnetRequest struct {
	Name    string `json:"name"`
	CIDR    string `json:"cidr"`
	Type    string `json:"type"`
	Gateway string `json:"gateway"`
}

// normalize trims the request and fills in the default type, or says what is wrong with it.
func (s *subnetRequest) normalize() *apiError {
	s.Name = strings.TrimSpace(s.Name)
	s.CIDR = strings.TrimSpace(s.CIDR)
	if s.Name == "" || s.CIDR == "" {
		return &apiError{http.StatusBadRequest, "INVALID_SUBNET_REQUEST", "name and cidr are required"}
	}
	if s.Type == "" {
		s.Type = "private"
	}
	if s.Type != "private" && s.Type != "public" {
		return &apiError{http.StatusBadRequest, "SUBNET_TYPE_INVALID", "type must be private or public"}
	}
	return nil
}

// checkSubnetPlan checks the subnets of a new VPC against the VPC CIDR and each other before anything is
// created, so a mistake in the third subnet does not create and then roll back the VPC and two subnets.
// The store checks the same again when each subnet is saved.
func checkSubnetPlan(vpcCIDR string, subnets []subnetRequest) *apiError {
	vpc, err := netip.ParsePrefix(vpcCIDR)
	if err != nil {
		return &apiError{http.StatusBadRequest, "NETWORK_CIDR_INVALID", "vpc cidr is invalid"}
	}
	prefixes := make([]netip.Prefix, len(subnets))
	names := map[string]string{}
	for i := range subnets {
		if apiErr := subnets[i].normalize(); apiErr != nil {
			apiErr.message = fmt.Sprintf("subnet %d: %s", i+1, apiErr.message)
			return apiErr
		}
		s := subnets[i]
		prefix, err := netip.ParsePrefix(s.CIDR)
		if err != nil || !prefix.Addr().Is4() {
			return &apiError{http.StatusBadRequest, "SUBNET_CIDR_INVALID", fmt.Sprintf("subnet %s: cidr is invalid", s.Name)}
		}
		prefix = prefix.Masked()
		if prefix.Bits() > 28 {
			return &apiError{http.StatusBadRequest, "SUBNET_CIDR_INVALID", fmt.Sprintf("subnet %s: cidr must be /28 or larger", s.Name)}
		}
		if prefix.Bits() < vpc.Bits() || !vpc.Contains(prefix.Addr()) {
			return &apiError{http.StatusBadRequest, "SUBNET_CIDR_OUTSIDE_VPC", fmt.Sprintf("subnet %s: cidr must be inside the vpc cidr", s.Name)}
		}
		for j := 0; j < i; j++ {
			if prefixes[j].Overlaps(prefix) {
				return &apiError{http.StatusConflict, "SUBNET_CIDR_OVERLAP", fmt.Sprintf("subnet %s overlaps subnet %s", s.Name, subnets[j].Name)}
			}
		}
		prefixes[i] = prefix
		// Compare names as the IDs they become: "web_1" and "web-1" are the same subnet ID.
		key := storepkg.ResourceKey(s.Name)
		if key == "" {
			return &apiError{http.StatusBadRequest, "INVALID_SUBNET_REQUEST", fmt.Sprintf("subnet %d: name needs a letter or digit", i+1)}
		}
		if other, ok := names[key]; ok {
			return &apiError{http.StatusConflict, "SUBNET_NAME_TAKEN", fmt.Sprintf("subnet %s has the same name as %s", s.Name, other)}
		}
		names[key] = s.Name
	}
	return nil
}

// createSubnet saves a subnet in network and creates its cluster resources. If that fails it removes what
// it made (the record, and any cluster resources the provisioner got to), even when the client has gone.
// The caller holds the VPC lock.
func createSubnet(ctx context.Context, store Store, provisioner NetworkProvisioner, network domain.Network, request subnetRequest) (domain.Subnet, *apiError) {
	subnet, err := store.CreateSubnet(ctx, network.ProjectID, network.ID, request.Name, request.CIDR, request.Type, request.Gateway)
	if err != nil {
		switch {
		case errors.Is(err, storepkg.ErrNotFound):
			return domain.Subnet{}, &apiError{http.StatusNotFound, "NETWORK_NOT_FOUND", "network was not found"}
		case errors.Is(err, storepkg.ErrSubnetCIDRInvalid):
			return domain.Subnet{}, &apiError{http.StatusBadRequest, "SUBNET_CIDR_INVALID", "subnet cidr is invalid"}
		case errors.Is(err, storepkg.ErrSubnetCIDROutsideNetwork):
			return domain.Subnet{}, &apiError{http.StatusBadRequest, "SUBNET_CIDR_OUTSIDE_VPC", "subnet cidr must be inside the vpc cidr"}
		case errors.Is(err, storepkg.ErrSubnetCIDROverlap):
			return domain.Subnet{}, &apiError{http.StatusConflict, "SUBNET_CIDR_OVERLAP", "subnet cidr overlaps an existing subnet in this vpc"}
		case errors.Is(err, storepkg.ErrSubnetNameInvalid):
			return domain.Subnet{}, &apiError{http.StatusBadRequest, "INVALID_SUBNET_REQUEST", "subnet name needs a letter or digit"}
		case errors.Is(err, storepkg.ErrSubnetNameTaken):
			return domain.Subnet{}, &apiError{http.StatusConflict, "SUBNET_NAME_TAKEN", "a subnet with this name already exists in this vpc"}
		default:
			log.Printf("create subnet %s in %s: %v", request.Name, network.ID, err)
			return domain.Subnet{}, &apiError{http.StatusInternalServerError, "SUBNET_CREATE_FAILED", "failed to create subnet"}
		}
	}
	cleanup := context.WithoutCancel(ctx)
	publicSubnets, err := publicSubnetsOf(ctx, store, subnet, "")
	if err != nil {
		rollbackSubnet(cleanup, store, subnet, nil)
		return domain.Subnet{}, &apiError{http.StatusInternalServerError, "SUBNET_CREATE_FAILED", "failed to create subnet"}
	}
	if err := provisioner.CreateSubnet(ctx, network.OVNVPCName, subnet, publicSubnets); err != nil {
		log.Printf("provision subnet %s: %v", subnet.ID, err)
		// The provisioner may have made the Subnet, NAD or an EIP before failing: remove them as a delete would,
		// leaving the other public subnets' NAT gateway in place.
		var otherPublic []domain.Subnet
		for _, s := range publicSubnets {
			if s.ID != subnet.ID {
				otherPublic = append(otherPublic, s)
			}
		}
		cleanup, cancel := context.WithTimeout(cleanup, changeTimeout)
		defer cancel()
		rollbackSubnet(cleanup, store, subnet, func() error {
			return provisioner.DeleteSubnet(cleanup, network.OVNVPCName, subnet, otherPublic)
		})
		closeToGoneSubnet(cleanup, provisioner, network)
		return domain.Subnet{}, &apiError{http.StatusBadGateway, "SUBNET_PROVISION_FAILED", "failed to provision subnet"}
	}
	return subnet, nil
}

// vpcStays ends the answer when a VPC could not be created and not be removed either.
const vpcStays = "the vpc could not be removed again; delete it"

// rollbackNetwork removes a VPC that could not be created whole: its subnets newest first (so the public
// subnet hosting the NAT gateway goes last), then the VPC. What the cluster does not let
// go stays in the database too, with the VPC, for the user to delete. It says whether the VPC is gone.
func rollbackNetwork(ctx context.Context, store Store, provisioner NetworkProvisioner, network domain.Network, created []domain.Subnet) bool {
	// Each step gets its own time: a subnet waits for its last pods.
	step := func(run func(ctx context.Context) error) error {
		ctx, cancel := context.WithTimeout(ctx, changeTimeout)
		defer cancel()
		return run(ctx)
	}
	for i := len(created) - 1; i >= 0; i-- {
		subnet := created[i]
		var remainingPublic []domain.Subnet
		if subnet.Type == "public" {
			for _, s := range created[:i] {
				if s.Type == "public" {
					remainingPublic = append(remainingPublic, s)
				}
			}
		}
		if err := step(func(ctx context.Context) error {
			_, err := store.DeleteSubnet(ctx, network.ProjectID, subnet.ID, func() error {
				return provisioner.DeleteSubnet(ctx, network.OVNVPCName, subnet, remainingPublic)
			})
			return err
		}); err != nil {
			log.Printf("roll back vpc %s: delete subnet %s: %v", network.ID, subnet.ID, err)
		}
	}
	var groups []domain.SecurityGroup
	if err := step(func(ctx context.Context) (err error) {
		groups, err = store.ListSecurityGroups(ctx, network.ProjectID, network.ID)
		return err
	}); err != nil {
		log.Printf("roll back vpc %s: list security groups: %v", network.ID, err)
	}
	if err := step(func(ctx context.Context) error {
		_, err := store.DeleteNetwork(ctx, network.ProjectID, network.ID, func() error {
			return provisioner.DeleteNetwork(ctx, network)
		})
		return err
	}); err != nil {
		log.Printf("roll back vpc %s: %v", network.ID, err)
		return false
	}
	_ = step(func(ctx context.Context) error {
		deleteSecurityGroupResources(ctx, provisioner, groups)
		return nil
	})
	return true
}

// refuseWithoutVPCNetworking answers 409 when the cluster has no VPC networking: a VPC or subnet made there
// would be a record no VM can use. Listing and deleting what is already there still work.
func refuseWithoutVPCNetworking(w http.ResponseWriter, deps Dependencies) bool {
	if !deps.VPCNetworkingUnavailable {
		return false
	}
	writeError(w, http.StatusConflict, "VPC_NETWORKING_UNAVAILABLE", "this cluster has no VPC networking")
	return true
}

// statusReadTimeout bounds each cluster read in a list, so a slow API server costs a stale status, not the list.
var statusReadTimeout = 3 * time.Second

// liveNetworkStatus replaces a VPC's stored status, which only says the record was saved, with what the cluster
// reports. On a cluster without VPC networking nothing was made, so the VPC is Unavailable. If the cluster
// cannot be read before ctx ends the status is statusUnknown.
func liveNetworkStatus(ctx context.Context, deps Dependencies, network domain.Network) domain.Network {
	if deps.VPCNetworkingUnavailable {
		network.Status = "Unavailable"
		return network
	}
	if deps.NetworkStatusReader == nil {
		return network
	}
	status, message, err := deps.NetworkStatusReader.GetNetworkStatus(ctx, network)
	if err != nil {
		log.Printf("read vpc %s status: %v", network.ID, err)
		status, message = statusUnknown, ""
	}
	network.Status, network.StatusMessage = status, message
	return network
}

// liveSubnetStatus is liveNetworkStatus for a subnet.
func liveSubnetStatus(ctx context.Context, deps Dependencies, subnet domain.Subnet) domain.Subnet {
	if deps.VPCNetworkingUnavailable {
		subnet.Status = "Unavailable"
		return subnet
	}
	if deps.NetworkStatusReader == nil {
		return subnet
	}
	status, message, err := deps.NetworkStatusReader.GetSubnetStatus(ctx, subnet)
	if err != nil {
		log.Printf("read subnet %s status: %v", subnet.ID, err)
		status, message = statusUnknown, ""
	}
	subnet.Status, subnet.StatusMessage = status, message
	return subnet
}

// statusReads is how many states are read at the same time.
const statusReads = 8

// showStatuses puts the cluster's state on each item, with one limit for them all.
func showStatuses[T any](ctx context.Context, deps Dependencies, items []T, live func(context.Context, Dependencies, T) T) {
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	readTogether(items, func(item *T) { *item = live(ctx, deps, *item) })
}

// readTogether calls read for each item, for statusReads of them at the same time.
func readTogether[T any](items []T, read func(item *T)) {
	var wg crash.Group
	slots := make(chan struct{}, statusReads)
	for i := range items {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			read(&items[i])
		})
	}
	wg.Wait()
}

// refuseUnusableSubnet refuses to put something new into a subnet that is partly or wholly gone from the cluster. The
// caller holds the VPC's lock. When the cluster cannot be asked it leaves the failure to provisioning.
func refuseUnusableSubnet(ctx context.Context, deps Dependencies, subnet domain.Subnet) *apiError {
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	switch liveSubnetStatus(ctx, deps, subnet).Status {
	case domain.SubnetDeleting, domain.SubnetMissing:
		return &apiError{http.StatusConflict, "SUBNET_NOT_USABLE", "the subnet is being deleted or is not in the cluster; pick another one"}
	}
	return nil
}

// publicSubnetsAvailable says whether a public subnet can get out: there is VPC networking and the external
// network its NAT gateway attaches to exists. When the cluster cannot be asked, it says yes and leaves the
// failure to provisioning.
func publicSubnetsAvailable(ctx context.Context, deps Dependencies) bool {
	ok, err := readPublicSubnets(ctx, deps)
	if err != nil {
		log.Printf("look up external network %s: %v", deps.OVNExternalNetwork, err)
		return true
	}
	return ok
}

func readPublicSubnets(ctx context.Context, deps Dependencies) (bool, error) {
	if deps.VPCNetworkingUnavailable {
		return false, nil
	}
	if deps.NetworkStatusReader == nil || deps.OVNExternalNetwork == "" {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	return deps.NetworkStatusReader.HasExternalNetwork(ctx, deps.OVNExternalNetwork)
}

func refusePublicSubnet(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "PUBLIC_SUBNETS_UNAVAILABLE", "this cluster has no external network for NAT; create a private subnet")
}

func writeNetworkLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NETWORK_NOT_FOUND", "network was not found")
		return
	}
	writeError(w, http.StatusInternalServerError, "NETWORK_LOOKUP_FAILED", "failed to look up network")
}
