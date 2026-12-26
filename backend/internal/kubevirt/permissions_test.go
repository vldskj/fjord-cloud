package kubevirt

import (
	"os"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// What is in a namespace belongs in a Role there: a ClusterRole gives it in every namespace.
func TestAPIClusterRoleHasOnlyClusterWideKinds(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/dev/fjord.yaml")
	if err != nil {
		t.Fatal(err)
	}
	clusterWide := []string{
		"kubeovn.io/*", "storage.k8s.io/storageclasses", "node.k8s.io/runtimeclasses",
		"apiextensions.k8s.io/customresourcedefinitions", "/namespaces", "/nodes",
	}
	found := 0
	for _, document := range strings.Split(string(raw), "\n---\n") {
		var role rbacv1.ClusterRole
		if err := yaml.Unmarshal([]byte(document), &role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		found++
		for _, rule := range role.Rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					if !slices.Contains(clusterWide, group+"/"+resource) && !slices.Contains(clusterWide, group+"/*") {
						t.Errorf("%s: %s/%s with %v in every namespace", role.Name, group, resource, rule.Verbs)
					}
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("found %d cluster roles, want 1", found)
	}
}
