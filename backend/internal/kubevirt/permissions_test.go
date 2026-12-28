package kubevirt

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// apiNeeds are the calls of this package, by namespace ("" is the whole cluster): "group/resource: verbs", or
// "group/resource name: verbs" where the role has to name the one object. A new call belongs here and in the manifests.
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
	},
	"fjord-containers": {
		"/pods: get list create patch delete",
		"/pods/log: get",
		"/pods/exec: create",
	},
	"fjord-kubernetes": {
		"kamaji.clastix.io/tenantcontrolplanes: get list create update delete",
		"/pods: list",
		"apps/statefulsets: get create delete",
		"batch/cronjobs: get create delete",
		"/services: get create",
		"/secrets: get create",
		"/configmaps: get",
		"/persistentvolumeclaims: get create delete",
	},
	"cdi":             {"/configmaps cdi-uploadproxy-signer-bundle: get"},
	"kubevirt":        {"/pods: list", "/configmaps kubevirt-ca: get"},
	"kube-node-lease": {"coordination.k8s.io/leases: list"},
	"fjord-system": {
		"/serviceaccounts/token fjord-host-stats: create",
		"batch/cronjobs fjord-postgres-backup: get",
	},
	"": {
		"kubeovn.io/vpcs: get list create update patch delete",
		"kubeovn.io/subnets: get list create update patch delete",
		"kubeovn.io/vpc-nat-gateways: get list create update delete",
		"kubeovn.io/iptables-eips: get list create update patch delete",
		"kubeovn.io/iptables-fip-rules: get list create patch delete",
		"kubeovn.io/iptables-snat-rules: get create update delete",
		"kubeovn.io/security-groups: get list create update delete",
		"kubeovn.io/ips: list",
		"kamaji.clastix.io/datastores: get create delete",
		"storage.k8s.io/storageclasses: get",
		"node.k8s.io/runtimeclasses: get",
		"apiextensions.k8s.io/customresourcedefinitions: get",
		"/namespaces: get",
		"/nodes: list",
	},
}

// apiRules reads the rules the manifests give the API, by namespace. What is given on one cluster only counts too.
func apiRules(t *testing.T) map[string][]rbacv1.PolicyRule {
	t.Helper()
	var manifests []string
	err := filepath.WalkDir("../../../deploy", func(path string, _ fs.DirEntry, err error) error {
		if err != nil || filepath.Ext(path) != ".yaml" {
			return err
		}
		raw, err := os.ReadFile(path)
		manifests = append(manifests, string(raw))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return apiRulesIn(t, strings.Join(manifests, "\n---\n"))
}

func apiRulesIn(t *testing.T, manifests string) map[string][]rbacv1.PolicyRule {
	t.Helper()
	roles, rules := map[string][]rbacv1.PolicyRule{}, map[string][]rbacv1.PolicyRule{}
	var bound []rbacv1.RoleBinding
	for _, document := range strings.Split(manifests, "\n---\n") {
		var is struct{ Kind string }
		if err := yaml.Unmarshal([]byte(document), &is); err != nil {
			t.Fatal(err)
		}
		var role rbacv1.Role // a ClusterRole has the same fields and no namespace
		var binding rbacv1.RoleBinding
		var err error
		switch is.Kind {
		case "Role", "ClusterRole":
			err = yaml.Unmarshal([]byte(document), &role)
			roles[role.Namespace+"/"+role.Name] = role.Rules
		case "RoleBinding", "ClusterRoleBinding":
			err = yaml.Unmarshal([]byte(document), &binding)
			bound = append(bound, binding)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range bound {
		if !slices.ContainsFunc(b.Subjects, func(s rbacv1.Subject) bool { return s.Name == "fjord-api" && s.Namespace == "fjord-system" }) {
			continue
		}
		of := b.Namespace
		if b.RoleRef.Kind == "ClusterRole" {
			of = ""
		}
		role, ok := roles[of+"/"+b.RoleRef.Name]
		if !ok {
			t.Errorf("namespace %q: the API is given the %s %s, which is not in deploy", b.Namespace, b.RoleRef.Kind, b.RoleRef.Name)
		}
		rules[b.Namespace] = append(rules[b.Namespace], role...)
	}
	return rules
}

// rights are what rules allow, written as in apiNeeds but with one verb each.
func rights(rules []rbacv1.PolicyRule) map[string]bool {
	all := map[string]bool{}
	for _, rule := range rules {
		names := []string{""}
		if len(rule.ResourceNames) > 0 {
			names = nil
			for _, name := range rule.ResourceNames {
				names = append(names, " "+name)
			}
		}
		for _, url := range rule.NonResourceURLs {
			all[url+": "+strings.Join(rule.Verbs, " ")] = true
		}
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, name := range names {
					for _, verb := range rule.Verbs {
						all[group+"/"+resource+name+": "+verb] = true
					}
				}
			}
		}
	}
	return all
}

func neededRights(namespace string) map[string]bool {
	all := map[string]bool{}
	for _, need := range apiNeeds[namespace] {
		what, verbs, _ := strings.Cut(need, ": ")
		for _, verb := range strings.Fields(verbs) {
			all[what+": "+verb] = true
		}
	}
	return all
}

// notIn returns the rights that are not in others.
func notIn(others, rights map[string]bool) []string {
	var found []string
	for right := range rights {
		if !others[right] {
			found = append(found, right)
		}
	}
	slices.Sort(found)
	return found
}

func TestAPIMayDoWhatItDoes(t *testing.T) {
	rules := apiRules(t)
	for namespace := range apiNeeds {
		for _, right := range notIn(rights(rules[namespace]), neededRights(namespace)) {
			t.Errorf("namespace %q: the API may not %s", namespace, right)
		}
	}
}

// Rights that no call uses do not belong in a role.
func TestAPIMayDoNoMore(t *testing.T) {
	for namespace, rules := range apiRules(t) {
		for _, right := range notIn(neededRights(namespace), rights(rules)) {
			t.Errorf("namespace %q: the API need not %s", namespace, right)
		}
	}
}

// The test above is of use only if it sees a role that got wider, in whatever way.
func TestWiderRightsAreSeen(t *testing.T) {
	const manifests = `kind: Role
metadata: {name: r, namespace: cdi}
rules:
  - {apiGroups: [""], resources: [configmaps], resourceNames: [cdi-uploadproxy-signer-bundle], verbs: [get]}
---
kind: RoleBinding
metadata: {name: r, namespace: cdi}
roleRef: {kind: Role, name: r}
subjects: [{kind: ServiceAccount, name: fjord-api, namespace: fjord-system}]`
	const signer = "/configmaps cdi-uploadproxy-signer-bundle: "
	for _, c := range []struct {
		from, to string
		more     []string
	}{
		{"", "", nil},
		{"resourceNames: [cdi-uploadproxy-signer-bundle], ", "", []string{"/configmaps: get"}},
		{"signer-bundle]", "signer-bundle, other]", []string{"/configmaps other: get"}},
		{"verbs: [get]", "verbs: [get, patch]", []string{signer + "patch"}},
		{"verbs: [get]", `verbs: ["*"]`, []string{signer + "*"}},
		{"[configmaps]", "[configmaps, secrets]", []string{"/secrets cdi-uploadproxy-signer-bundle: get"}},
		{"subjects: [", "subjects: [{kind: ServiceAccount, name: other, namespace: cdi}, ", nil},
	} {
		if !strings.Contains(manifests, c.from) {
			t.Fatalf("no %q to change", c.from)
		}
		rules := apiRulesIn(t, strings.Replace(manifests, c.from, c.to, 1))["cdi"]
		if len(rules) == 0 {
			t.Errorf("%q: no rules found", c.to)
		}
		if more := notIn(neededRights("cdi"), rights(rules)); !slices.Equal(more, c.more) {
			t.Errorf("%q: sees %q, want %q", c.to, more, c.more)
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
