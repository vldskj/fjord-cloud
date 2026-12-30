package kubevirt

import (
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const kvirtDir = "../../../deploy/kvirt/"

// kvirtSetting is what the API on the kvirt cluster gets for a variable.
func kvirtSetting(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(kvirtDir + "api.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(raw), "- name: "+name+"\n")
	line, _, _ := strings.Cut(after, "\n")
	value, isValue := strings.CutPrefix(strings.TrimSpace(line), "value: ")
	if !found || !isValue {
		t.Fatalf("no value of %s", name)
	}
	return value
}

func gatewayPolicies(t *testing.T) map[string]networkingv1.NetworkPolicy {
	t.Helper()
	raw, err := os.ReadFile(kvirtDir + "gateway-egress.yaml")
	if err != nil {
		t.Fatal(err)
	}
	policies := map[string]networkingv1.NetworkPolicy{}
	for _, document := range strings.Split(string(raw), "\n---\n") {
		var policy networkingv1.NetworkPolicy
		if err := yaml.UnmarshalStrict([]byte(document), &policy); err != nil {
			t.Fatal(err)
		}
		if policy.Namespace != "fjord-vms" || !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) {
			t.Errorf("%s: %s, %v", policy.Name, policy.Namespace, policy.Spec.PolicyTypes)
		}
		if policy.Labels["fjord-cloud.io/policy"] != "gateway-egress" {
			t.Errorf("%s lacks the label it is turned off by", policy.Name)
		}
		policies[policy.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"]] = policy
	}
	return policies
}

// lets says whether a policy lets a pod connect to an address outside the cluster.
func lets(policy networkingv1.NetworkPolicy, address string, protocol corev1.Protocol, port int32) bool {
	to := netip.MustParseAddr(address)
	return slices.ContainsFunc(policy.Spec.Egress, func(rule networkingv1.NetworkPolicyEgressRule) bool {
		return slices.ContainsFunc(rule.To, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.IPBlock != nil && netip.MustParsePrefix(peer.IPBlock.CIDR).Contains(to) &&
				!slices.ContainsFunc(peer.IPBlock.Except, func(cidr string) bool { return netip.MustParsePrefix(cidr).Contains(to) })
		}) && (len(rule.Ports) == 0 || slices.ContainsFunc(rule.Ports, func(p networkingv1.NetworkPolicyPort) bool {
			return *p.Protocol == protocol && p.Port.IntVal == port
		}))
	})
}

func TestGatewayPodsReachOnlyWhatTheyAreFor(t *testing.T) {
	policies := gatewayPolicies(t)
	if len(policies) != 3 {
		t.Fatalf("%d policies", len(policies))
	}
	anchor := domain.Subnet{ID: "a", NetworkID: "vpc", CIDR: "10.20.1.0/24", Gateway: "10.20.1.1", NADName: "a"}
	egress, err := BuildEgressGatewayResource("fjord-vms", "image", "vpc", anchor, []domain.Subnet{anchor}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	component := func(labels map[string]any) string { return labels["app.kubernetes.io/component"].(string) }
	gateway := policies[component(egress["metadata"].(map[string]any)["labels"].(map[string]any))]
	dns := policies[component(vpcDNSLabels(domain.VPCDNS{}))]
	link := policies[component(kubernetesLinkLabels(KubernetesLink{}))]

	for _, server := range strings.Split(kvirtSetting(t, "FJORD_VM_DNS_SERVERS"), ",") {
		for name, policy := range map[string]networkingv1.NetworkPolicy{"gateway": gateway, "dns": dns} {
			if !lets(policy, server, corev1.ProtocolUDP, 53) || !lets(policy, server, corev1.ProtocolTCP, 53) {
				t.Errorf("%s: no dns from %s", name, server)
			}
			if lets(policy, server, corev1.ProtocolTCP, 80) {
				t.Errorf("%s: more than dns of %s", name, server)
			}
		}
	}
	if !lets(gateway, "1.1.1.1", corev1.ProtocolTCP, 443) || !lets(gateway, "8.8.8.8", corev1.ProtocolUDP, 53) || !lets(gateway, "1.1.1.1", "ICMP", 0) {
		t.Error("the gateway does not lead out")
	}
	if lets(dns, "1.1.1.1", corev1.ProtocolTCP, 443) || lets(link, "1.1.1.1", corev1.ProtocolTCP, 443) {
		t.Error("the dns server or the link reaches the internet")
	}

	blocked, err := config.Config{ReservedCIDRs: kvirtSetting(t, "FJORD_RESERVED_CIDRS"), EgressBlockedCIDRs: "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,100.64.0.0/10"}.EgressBlockedList()
	if err != nil {
		t.Fatal(err)
	}
	for _, cidr := range append(blocked, "198.18.0.0/15") { // the VPCs' own DNS address is in the last
		address := netip.MustParsePrefix(cidr).Addr().Next().Next().Next().String()
		for name, policy := range policies {
			if lets(policy, address, corev1.ProtocolTCP, 443) {
				t.Errorf("%s reaches %s", name, address)
			}
		}
	}

	// The link's only way is to the control planes.
	if len(link.Spec.Egress) != 1 || len(link.Spec.Egress[0].To) != 1 {
		t.Fatalf("the link: %+v", link.Spec.Egress)
	}
	to := link.Spec.Egress[0].To[0]
	if to.IPBlock != nil || to.PodSelector != nil || to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "fjord-kubernetes" {
		t.Errorf("the link reaches %+v", to)
	}
	var ports []int32
	for _, port := range link.Spec.Egress[0].Ports {
		ports = append(ports, port.Port.IntVal)
	}
	if !slices.Equal(ports, []int32{kubernetesAPIPort, kubernetesTunnelPort}) {
		t.Errorf("the link's ports: %v", ports)
	}
}
