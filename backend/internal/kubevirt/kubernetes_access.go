package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Every member has an account of their own in a user's cluster: a ServiceAccount that is bound to cluster-admin.

const (
	// kubernetesAdminGroup is whom the administrator's certificate belongs to. Nobody is given that certificate.
	kubernetesAdminGroup = "kubeadm:cluster-admins"
	clusterAdminRole     = "cluster-admin"
	rbacGroup            = "rbac.authorization.k8s.io"
	// accessPage and accessPages bound what is read of a cluster whose users make very many bindings.
	accessPage, accessPages = 250, 20
	// accessGrantsShown is the most grants that are reported of one cluster.
	accessGrantsShown = 50
	// accessStrays is the most accounts that nobody is known to have that are taken away at once.
	accessStrays = 50
)

var (
	serviceAccounts     = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	clusterRoleBindings = schema.GroupVersionResource{Group: rbacGroup, Version: "v1", Resource: "clusterrolebindings"}
	roleBindings        = schema.GroupVersionResource{Group: rbacGroup, Version: "v1", Resource: "rolebindings"}

	// ErrAccessLeaving is returned when a member's earlier account has not gone yet.
	ErrAccessLeaving = errors.New("the earlier account in the cluster has not gone yet")
)

// accessAccount names a member's account and its binding. A user's ID may end with a hyphen, and a name may not.
func accessAccount(userID string) string { return "fjord-" + userID + "-user" }

func accessUser(account string) (string, bool) {
	id, ok := strings.CutPrefix(account, "fjord-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, "-user")
	return id, ok && id != ""
}

// IssueKubeconfig makes a kubeconfig for a member of a cluster's project. The member's account is kept if its UID is
// keep. Otherwise it is made anew, and all kubeconfigs of the one before stop working. The kubeconfig is a secret: it must not be logged or saved.
func (c *ControlPlanes) IssueKubeconfig(ctx context.Context, id, userID, keep string) (domain.KubernetesKubeconfig, error) {
	none := domain.KubernetesKubeconfig{}
	// This one leads to the address in the VPC.
	admin, err := c.kubeconfig(ctx, id, "admin.conf")
	if err != nil {
		return none, err
	}
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return none, err
	}
	name := accessAccount(userID)
	if account, err := client.Resource(serviceAccounts).Namespace(kubeSystem).Get(ctx, name, metav1.GetOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return none, fmt.Errorf("read account: %w", err)
	} else if err != nil || keep == "" || string(account.GetUID()) != keep {
		if err := withdrawAccess(ctx, client, name); err != nil {
			return none, err
		}
	}
	uid, err := ensureAccess(ctx, client, name)
	if err != nil {
		return none, err
	}
	request := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest", "metadata": map[string]any{"name": name},
		"spec": map[string]any{"expirationSeconds": int64(domain.KubeconfigLifetime / time.Second)},
	}}
	answer, err := client.Resource(serviceAccounts).Namespace(kubeSystem).Create(ctx, request, metav1.CreateOptions{}, "token")
	if err != nil {
		return none, fmt.Errorf("make token: %w", err)
	}
	token, _, _ := unstructured.NestedString(answer.Object, "status", "token")
	until, _, _ := unstructured.NestedString(answer.Object, "status", "expirationTimestamp")
	expires, err := time.Parse(time.RFC3339, until)
	if err != nil || token == "" {
		return none, errors.New("the cluster gave no token")
	}
	content, err := memberKubeconfig(admin, userID, token)
	if err != nil {
		return none, err
	}
	return domain.KubernetesKubeconfig{Content: content, AccountUID: uid, ExpiresAt: expires}, nil
}

// memberKubeconfig keeps of the administrator's kubeconfig only how to reach the cluster.
func memberKubeconfig(admin []byte, userID, token string) ([]byte, error) {
	config, err := clientcmd.Load(admin)
	if err != nil {
		return nil, errors.New("the kubeconfig cannot be read") // the error could hold a part of it
	}
	current := config.Contexts[config.CurrentContext]
	if current == nil || config.Clusters[current.Cluster] == nil {
		return nil, errors.New("the kubeconfig names no cluster")
	}
	cluster, name := current.Cluster, userID+"@"+current.Cluster
	content, err := clientcmd.Write(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{cluster: config.Clusters[cluster]},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{userID: {Token: token}},
		Contexts:       map[string]*clientcmdapi.Context{name: {Cluster: cluster, AuthInfo: userID}},
		CurrentContext: name,
	})
	if err != nil {
		return nil, errors.New("the kubeconfig cannot be written")
	}
	return content, nil
}

// ensureAccess makes a member's account and binding, or puts them right, and returns the account's UID.
func ensureAccess(ctx context.Context, client dynamic.Interface, name string) (string, error) {
	labels := map[string]any{"app.kubernetes.io/managed-by": "fjord"}
	accounts := client.Resource(serviceAccounts).Namespace(kubeSystem)
	account, err := accounts.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		account, err = accounts.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ServiceAccount", "metadata": map[string]any{"name": name, "namespace": kubeSystem, "labels": labels},
		}}, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("make account: %w", err)
	}
	if account.GetDeletionTimestamp() != nil {
		return "", ErrAccessLeaving
	}
	bindings := client.Resource(clusterRoleBindings)
	want := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": rbacGroup + "/v1", "kind": "ClusterRoleBinding", "metadata": map[string]any{"name": name, "labels": labels},
		"roleRef":  map[string]any{"apiGroup": rbacGroup, "kind": "ClusterRole", "name": clusterAdminRole},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "namespace": kubeSystem, "name": name}},
	}}
	binding, err := bindings.Get(ctx, name, metav1.GetOptions{})
	if err == nil && binding.GetDeletionTimestamp() != nil {
		return "", ErrAccessLeaving
	}
	if err == nil && !givesClusterAdmin(binding) { // what a binding gives cannot be changed
		if err := bindings.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("replace binding: %w", err)
		}
		_, err = bindings.Create(ctx, want, metav1.CreateOptions{})
	} else if err == nil {
		binding.Object["subjects"] = want.Object["subjects"]
		_, err = bindings.Update(ctx, binding, metav1.UpdateOptions{})
	} else if apierrors.IsNotFound(err) {
		_, err = bindings.Create(ctx, want, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("make binding: %w", err)
	}
	return string(account.GetUID()), nil
}

func givesClusterAdmin(binding *unstructured.Unstructured) bool {
	kind, _, _ := unstructured.NestedString(binding.Object, "roleRef", "kind")
	name, _, _ := unstructured.NestedString(binding.Object, "roleRef", "name")
	return kind == "ClusterRole" && name == clusterAdminRole
}

func hasSubjects(binding *unstructured.Unstructured) bool {
	subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
	return len(subjects) > 0
}

// emptyBinding takes everybody out of a binding. An object that is asked to go still counts until it has, which its
// finalizers can put off, so a binding is emptied before it is deleted.
func emptyBinding(ctx context.Context, client dynamic.Interface, name string) error {
	_, err := client.Resource(clusterRoleBindings).Patch(ctx, name, types.MergePatchType, []byte(`{"subjects":[]}`), metav1.PatchOptions{})
	return err
}

// withdrawAccess ends what a member can do in a cluster. A cluster that is full takes deletions only, so each step is
// tried whatever became of the one before, and what is left at the end decides.
func withdrawAccess(ctx context.Context, client dynamic.Interface, name string) error {
	accounts, bindings := client.Resource(serviceAccounts).Namespace(kubeSystem), client.Resource(clusterRoleBindings)
	var failures []error
	note := func(err error) {
		if err != nil && !apierrors.IsNotFound(err) {
			failures = append(failures, err)
		}
	}
	note(emptyBinding(ctx, client, name))
	note(bindings.Delete(ctx, name, metav1.DeleteOptions{}))
	note(accounts.Delete(ctx, name, metav1.DeleteOptions{}))
	binding, err := bindings.Get(ctx, name, metav1.GetOptions{})
	if err == nil && !hasSubjects(binding) || apierrors.IsNotFound(err) {
		account, err := accounts.Get(ctx, name, metav1.GetOptions{})
		if err == nil && account.GetDeletionTimestamp() != nil || apierrors.IsNotFound(err) {
			return nil
		}
		note(err)
	}
	note(err)
	if len(failures) == 0 {
		return errors.New("the account is still there")
	}
	return errors.Join(failures...)
}

// KeepAccess leaves in a cluster only the accounts in known, a member's ID to the UID of the account that was made for
// them, or "" when it has to go, and closes the administrator's certificate. It returns what became of it also with an
// error. Who else is an administrator it only names: the cluster's users alone can know why.
func (c *ControlPlanes) KeepAccess(ctx context.Context, id string, known map[string]string) (domain.KubernetesAccessState, error) {
	state := domain.KubernetesAccessState{Failures: map[string]domain.KubernetesAccessFailure{}, OthersUnknown: true}
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return state, err
	}
	var errs []error
	withdraw := func(user string) {
		if err := withdrawAccess(ctx, client, accessAccount(user)); err != nil {
			state.Failures[user] = accessFailure(err)
			errs = append(errs, fmt.Errorf("withdraw access: %w", err))
		} else {
			state.Removed = append(state.Removed, user)
		}
	}
	// By name and before anything is listed: the cluster's users can make lists too long to read.
	for user, uid := range known {
		if uid != "" {
			account, err := client.Resource(serviceAccounts).Namespace(kubeSystem).Get(ctx, accessAccount(user), metav1.GetOptions{})
			if err == nil && string(account.GetUID()) == uid {
				continue
			}
			if err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("read account: %w", err))
				continue
			}
		}
		withdraw(user)
	}
	if open, err := closeAdminGroup(ctx, client); err != nil {
		if open {
			state.Failures[""] = accessFailure(err)
		}
		errs = append(errs, fmt.Errorf("close the administrator's certificate: %w", err))
	}
	accounts, accountsErr := listTenant(ctx, client.Resource(serviceAccounts).Namespace(kubeSystem))
	bindings, bindingsErr := listTenant(ctx, client.Resource(clusterRoleBindings))
	// In a namespace too, a binding of the administrator's group would keep that certificate of use.
	inNamespaces, inNamespacesErr := listTenant(ctx, client.Resource(roleBindings))
	strays := 0
	for _, object := range slices.Concat(accounts, bindings) {
		user, ok := accessUser(object.GetName())
		_, isKnown := known[user]
		if !ok || isKnown || slices.Contains(state.Removed, user) || state.Failures[user].Reason != "" {
			continue
		}
		if strays++; strays > accessStrays {
			break // the rest comes the next time
		}
		withdraw(user)
	}
	state.Others = otherAdmins(bindings)
	for _, binding := range inNamespaces {
		if subjects := subjectNames(&binding, true); len(subjects) > 0 {
			state.Others = append(state.Others, domain.KubernetesAdminGrant{Name: binding.GetNamespace() + "/" + binding.GetName(), Subjects: subjects})
		}
	}
	state.OthersUnknown = bindingsErr != nil || inNamespacesErr != nil || len(state.Others) > accessGrantsShown
	state.Others = state.Others[:min(len(state.Others), accessGrantsShown)]
	return state, errors.Join(append(errs, accountsErr, bindingsErr, inNamespacesErr)...)
}

// closeAdminGroup leaves the binding of the administrator's group there and empty. Kamaji makes it again when it is
// gone, and otherwise does not look at whom it names. With an error it says whether the group is known to have rights.
func closeAdminGroup(ctx context.Context, client dynamic.Interface) (open bool, err error) {
	bindings := client.Resource(clusterRoleBindings)
	binding, err := bindings.Get(ctx, kubernetesAdminGroup, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = bindings.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": rbacGroup + "/v1", "kind": "ClusterRoleBinding", "metadata": map[string]any{"name": kubernetesAdminGroup},
			"roleRef": map[string]any{"apiGroup": rbacGroup, "kind": "ClusterRole", "name": clusterAdminRole},
		}}, metav1.CreateOptions{})
		return false, err
	}
	if err != nil || !hasSubjects(binding) {
		return false, err
	}
	return true, emptyBinding(ctx, client, kubernetesAdminGroup)
}

// otherAdmins are the bindings that make somebody an administrator and that Fjord did not make.
func otherAdmins(bindings []unstructured.Unstructured) []domain.KubernetesAdminGrant {
	var grants []domain.KubernetesAdminGrant
	for i := range bindings {
		name := bindings[i].GetName()
		// Kubernetes makes the one called cluster-admin itself, for a group that nobody can be put in.
		if _, ours := accessUser(name); ours || name == kubernetesAdminGroup {
			continue
		}
		subjects := subjectNames(&bindings[i], !givesClusterAdmin(&bindings[i]))
		if name == clusterAdminRole && slices.Equal(subjects, []string{"system:masters"}) || len(subjects) == 0 {
			continue
		}
		grants = append(grants, domain.KubernetesAdminGrant{Name: name, Subjects: subjects})
	}
	return grants
}

// subjectNames are whom a binding names, or only the administrator's group.
func subjectNames(binding *unstructured.Unstructured, onlyAdminGroup bool) []string {
	subjects, _, _ := unstructured.NestedSlice(binding.Object, "subjects")
	var names []string
	for _, item := range subjects {
		subject, _ := item.(map[string]any)
		name, _ := subject["name"].(string)
		if onlyAdminGroup && (subject["kind"] != "Group" || name != kubernetesAdminGroup) {
			continue
		}
		if namespace, _ := subject["namespace"].(string); subject["kind"] == "ServiceAccount" {
			name = namespace + "/" + name
		}
		if len(names) < accessGrantsShown {
			names = append(names, name)
		}
	}
	return names
}

func listTenant(ctx context.Context, resource dynamic.ResourceInterface) ([]unstructured.Unstructured, error) {
	var items []unstructured.Unstructured
	next := ""
	for range accessPages {
		list, err := resource.List(ctx, metav1.ListOptions{Limit: accessPage, Continue: next})
		if err != nil {
			return items, err
		}
		items = append(items, list.Items...)
		if next = list.GetContinue(); next == "" {
			return items, nil
		}
	}
	return items, errors.New("there are too many to read")
}

// refusedBy finds the name of what in a cluster refused a change: its users can put policies and webhooks there.
var refusedBy = regexp.MustCompile(`(?:ValidatingAdmissionPolicy '|admission webhook "|failed calling webhook ")([-.a-z0-9]{1,253})['"]`)

func accessFailure(err error) domain.KubernetesAccessFailure {
	if found := refusedBy.FindStringSubmatch(err.Error()); found != nil {
		return domain.KubernetesAccessFailure{Reason: domain.KubernetesAccessRefused, By: found[1]}
	}
	return domain.KubernetesAccessFailure{Reason: domain.KubernetesAccessUnreachable}
}
