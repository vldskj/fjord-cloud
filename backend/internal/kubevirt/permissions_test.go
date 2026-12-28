package kubevirt

import (
	"os"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// apiNeeds are the calls of this package, by namespace ("" is the whole cluster): "group/resource: verbs". A new call
// belongs here and in deploy/dev/fjord.yaml.
//
// Apply also reads and updates what exists, but the API may not do that to a Secret, which it must not read, nor to a
// VolumeSnapshot, which is made once. DeleteAndWait patches what does not go.
var apiNeeds = map[string][]string{
	"fjord-vms": {
		"kubevirt.io/virtualmachines: get list create update patch delete",
		"kubevirt.io/virtualmachineinstances: get list patch",
		"kubevirt.io/virtualmachineinstancemigrations: get create delete",
		"subresources.kubevirt.io/virtualmachines/stop: update",
		"subresources.kubevirt.io/virtualmachines/restart: update",
		"subresources.kubevirt.io/virtualmachineinstances/console: get",
		"subresources.kubevirt.io/virtualmachineinstances/vnc: get",
		"cdi.kubevirt.io/datavolumes: get list create update delete",
		"cdi.kubevirt.io/datavolumes/source: create",
		"upload.cdi.kubevirt.io/uploadtokenrequests: create",
		"snapshot.storage.k8s.io/volumesnapshots: get list create delete",
		"k8s.cni.cncf.io/network-attachment-definitions: get list create update delete",
		"/persistentvolumeclaims: get list delete",
		"/events: list",
		"/pods: list patch",
		"/pods/log: get",
		"/configmaps: get create update delete",
		"/secrets: create",
		"apps/deployments: get list create update patch delete",
		"batch/jobs: get create delete",
	},
	"fjord-containers": {
		"/pods: get list create patch delete",
		"/pods/log: get",
		"/pods/exec: create",
	},
	"fjord-kubernetes": {
		"kamaji.clastix.io/tenantcontrolplanes: get list create update delete",
		"/pods: list",
		"/secrets: get",
	},
	"cdi":             {"/configmaps: get"},
	"kubevirt":        {"/pods: list", "/configmaps: get"},
	"kube-node-lease": {"coordination.k8s.io/leases: list"},
	"fjord-system":    {"/serviceaccounts/token: create"},
	"": {
		"kubeovn.io/vpcs: get list create update patch delete",
		"kubeovn.io/subnets: get list create update patch delete",
		"kubeovn.io/vpc-nat-gateways: get list create update delete",
		"kubeovn.io/iptables-eips: get list create update patch delete",
		"kubeovn.io/iptables-fip-rules: get list create patch delete",
		"kubeovn.io/iptables-snat-rules: get create update delete",
		"kubeovn.io/security-groups: get list create update delete",
		"kubeovn.io/ips: list",
		"storage.k8s.io/storageclasses: get",
		"node.k8s.io/runtimeclasses: get",
		"apiextensions.k8s.io/customresourcedefinitions: get",
		"/namespaces: get",
		"/nodes: list",
		"/persistentvolumes: get",
	},
}

// apiRules reads the rules the manifests give the API, by namespace.
func apiRules(t *testing.T) map[string][]rbacv1.PolicyRule {
	t.Helper()
	raw, err := os.ReadFile("../../../deploy/dev/fjord.yaml")
	if err != nil {
		t.Fatal(err)
	}
	roles, bindings := map[string][]rbacv1.PolicyRule{}, map[string][]rbacv1.PolicyRule{}
	var bound []rbacv1.RoleBinding
	for _, document := range strings.Split(string(raw), "\n---\n") {
		var role rbacv1.Role // a ClusterRole has the same fields and no namespace
		if err := yaml.Unmarshal([]byte(document), &role); err != nil {
			t.Fatal(err)
		}
		switch role.Kind {
		case "Role", "ClusterRole":
			roles[role.Namespace+"/"+role.Name] = role.Rules
		case "RoleBinding", "ClusterRoleBinding":
			var binding rbacv1.RoleBinding
			if err := yaml.Unmarshal([]byte(document), &binding); err != nil {
				t.Fatal(err)
			}
			bound = append(bound, binding)
		}
	}
	for _, b := range bound {
		if len(b.Subjects) == 1 && b.Subjects[0].Name == "fjord-api" && b.Subjects[0].Namespace == "fjord-system" {
			bindings[b.Namespace] = append(bindings[b.Namespace], roles[b.Namespace+"/"+b.RoleRef.Name]...)
		}
	}
	return bindings
}

func TestAPIMayDoWhatItDoes(t *testing.T) {
	rules := apiRules(t)
	for namespace, needs := range apiNeeds {
		for _, need := range needs {
			kind, verbs, _ := strings.Cut(need, ": ")
			group, resource, _ := strings.Cut(kind, "/")
			for _, verb := range strings.Fields(verbs) {
				if !slices.ContainsFunc(rules[namespace], func(r rbacv1.PolicyRule) bool {
					return slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb)
				}) {
					t.Errorf("namespace %q: the API may not %s %s", namespace, verb, kind)
				}
			}
		}
	}
}

// Rights that no call uses do not belong in a role.
func TestAPIMayDoNoMore(t *testing.T) {
	for namespace, rules := range apiRules(t) {
		needs := map[string][]string{}
		for _, need := range apiNeeds[namespace] {
			kind, verbs, _ := strings.Cut(need, ": ")
			needs[kind] = strings.Fields(verbs)
		}
		for _, rule := range rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					for _, verb := range rule.Verbs {
						if !slices.Contains(needs[group+"/"+resource], verb) {
							t.Errorf("namespace %q: the API need not %s %s/%s", namespace, verb, group, resource)
						}
					}
				}
			}
		}
	}
}

// What is in a namespace belongs in a Role there: a ClusterRole gives it in every namespace.
func TestAPIClusterRoleHasOnlyClusterWideKinds(t *testing.T) {
	var clusterWide []string
	for _, need := range apiNeeds[""] {
		kind, _, _ := strings.Cut(need, ": ")
		clusterWide = append(clusterWide, kind)
	}
	rules := apiRules(t)[""]
	if len(rules) == 0 {
		t.Fatal("no cluster role")
	}
	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				if !slices.Contains(clusterWide, group+"/"+resource) {
					t.Errorf("%s/%s with %v in every namespace", group, resource, rule.Verbs)
				}
			}
		}
	}
}

// Before a restore is finished the API runs read only and compares what it would change with what there is. It needs to
// get that, or to list it. What it may only create is written down as something to create, with a note that it may be
// there already.
func TestAPIMaySeeWhatItChanges(t *testing.T) {
	onlyCreated := map[string]bool{
		"/secrets": true, // for a VM's first boot: it must not read passwords, and every one gets a new name
		"upload.cdi.kubevirt.io/uploadtokenrequests": true, // an answer with a token, which nothing keeps
	}
	for namespace, rules := range apiRules(t) {
		verbs := map[string][]string{}
		for _, rule := range rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					verbs[group+"/"+resource] = append(verbs[group+"/"+resource], rule.Verbs...)
				}
			}
		}
		for kind, verbs := range verbs {
			may := func(any ...string) bool {
				return slices.ContainsFunc(any, func(verb string) bool { return slices.Contains(verbs, verb) })
			}
			// A subresource such as virtualmachines/stop is a call and nothing to compare.
			if strings.Count(kind, "/") == 1 && may("patch", "update", "delete", "*") && !may("get", "list", "*") {
				t.Errorf("namespace %q: the API may %v %s but neither get nor list it", namespace, verbs, kind)
			}
			if strings.Count(kind, "/") == 1 && may("create") && !may("get", "list", "*") && !onlyCreated[kind] {
				t.Errorf("namespace %q: the API may create %s but neither get nor list it", namespace, kind)
			}
		}
	}
}
