package kubevirt

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func adminBinding(name string, subjects ...any) *unstructured.Unstructured {
	return object(rbacGroup+"/v1", "ClusterRoleBinding", "", name, map[string]any{
		"roleRef": map[string]any{"apiGroup": rbacGroup, "kind": "ClusterRole", "name": "cluster-admin"}, "subjects": subjects})
}

func group(name string) map[string]any { return map[string]any{"kind": "Group", "name": name} }

func account(user, uid string) *unstructured.Unstructured {
	o := object("v1", "ServiceAccount", "kube-system", accessAccount(user), nil)
	o.SetUID("")
	_ = unstructured.SetNestedField(o.Object, uid, "metadata", "uid")
	return o
}

func subjectOf(user string) map[string]any {
	return map[string]any{"kind": "ServiceAccount", "namespace": "kube-system", "name": accessAccount(user)}
}

func TestIssueKubeconfig(t *testing.T) {
	ctx := context.Background()
	c, tenant := testTenant()
	var asked int64
	tenant.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		request := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		asked, _, _ = unstructured.NestedInt64(request.Object, "spec", "expirationSeconds")
		request.Object["status"] = map[string]any{"token": "the-token", "expirationTimestamp": "2027-03-27T00:00:00Z"}
		return true, request, nil
	})
	got, err := c.IssueKubeconfig(ctx, "k8s-1", "minji-", "")
	if err != nil {
		t.Fatal(err)
	}
	if asked != 90*24*3600 || got.ExpiresAt.Format(time.DateOnly) != "2027-03-27" {
		t.Errorf("asked for %d s, ends %v", asked, got.ExpiresAt)
	}
	config, err := clientcmd.Load(got.Content)
	if err != nil {
		t.Fatal(err)
	}
	current := config.Contexts[config.CurrentContext]
	if config.Clusters[current.Cluster].Server != "https://10.20.1.50:6443" || config.AuthInfos[current.AuthInfo].Token != "the-token" {
		t.Errorf("kubeconfig %+v", config)
	}
	if text := string(got.Content); strings.Contains(text, "client-") || strings.Contains(text, "aHVzaA") || len(config.AuthInfos) != 1 {
		t.Error("the administrator's certificate is in it")
	}
	binding, err := tenant.Resource(clusterRoleBindings).Get(ctx, "fjord-minji--user", metav1.GetOptions{})
	if err != nil || !givesClusterAdmin(binding) || !slices.Equal(subjectNames(binding, false), []string{"kube-system/fjord-minji--user"}) {
		t.Errorf("binding %v %v", binding, err)
	}
}

func TestKeepAccess(t *testing.T) {
	ctx := context.Background()
	c, tenant := testTenant(
		adminBinding(kubernetesAdminGroup, group(kubernetesAdminGroup)),
		adminBinding("cluster-admin", group("system:masters")),
		account("stays", "u1"), adminBinding(accessAccount("stays"), subjectOf("stays")),
		account("left", "u2"), adminBinding(accessAccount("left"), subjectOf("left")),
		account("again", "old"), adminBinding(accessAccount("again"), subjectOf("again")), // came back from a backup
		adminBinding(accessAccount("half"), subjectOf("half")), // its account is gone
		object("v1", "ServiceAccount", "kube-system", "coredns", nil),
		adminBinding("ci", map[string]any{"kind": "ServiceAccount", "namespace": "default", "name": "ci"}),
		adminBinding("monitoring", group(kubernetesAdminGroup)),
		object(rbacGroup+"/v1", "RoleBinding", "shop", "theirs", map[string]any{"roleRef": map[string]any{"kind": "Role", "name": "x"}, "subjects": []any{group(kubernetesAdminGroup), map[string]any{"kind": "User", "name": kubernetesAdminUser}}}),
		adminBinding("by-name", map[string]any{"kind": "User", "name": kubernetesAdminUser}),
		object(rbacGroup+"/v1", "RoleBinding", "shop", "harmless", map[string]any{"roleRef": map[string]any{"kind": "Role", "name": "x"}, "subjects": []any{group("dev")}}),
	)
	for range 2 {
		state, err := c.KeepAccess(ctx, "k8s-1", map[string]string{"stays": "u1", "again": "new", "gone": "u9", "left": ""})
		if err != nil || len(state.Failures) != 0 {
			t.Fatal(state.Failures, err)
		}
		var others []string
		for _, grant := range state.Others {
			others = append(others, grant.Name+"="+strings.Join(grant.Subjects, ","))
		}
		slices.Sort(others)
		if want := []string{"by-name=" + kubernetesAdminUser, "ci=default/ci", "monitoring=" + kubernetesAdminGroup, "shop/theirs=" + kubernetesAdminGroup + "," + kubernetesAdminUser}; !slices.Equal(others, want) {
			t.Errorf("others %v, want %v", others, want)
		}
	}
	admins, err := tenant.Resource(clusterRoleBindings).Get(ctx, kubernetesAdminGroup, metav1.GetOptions{})
	if err != nil || hasSubjects(admins) {
		t.Errorf("the administrator's binding has to be there and empty: %v %v", admins, err)
	}
	for user, stays := range map[string]bool{"stays": true, "left": false, "again": false, "half": false} {
		_, accountErr := tenant.Resource(serviceAccounts).Namespace(kubeSystem).Get(ctx, accessAccount(user), metav1.GetOptions{})
		_, bindingErr := tenant.Resource(clusterRoleBindings).Get(ctx, accessAccount(user), metav1.GetOptions{})
		if (accountErr == nil) != stays || (bindingErr == nil) != stays {
			t.Errorf("%s: account %v, binding %v", user, accountErr, bindingErr)
		}
	}
	if _, err := tenant.Resource(serviceAccounts).Namespace(kubeSystem).Get(ctx, "coredns", metav1.GetOptions{}); err != nil {
		t.Error("an account of the cluster went", err)
	}
	// Emptied before it goes: an object that waits for its finalizers still counts.
	emptied := false
	for _, action := range tenant.Actions() {
		if patch, ok := action.(k8stesting.PatchAction); ok && patch.GetName() == accessAccount("left") {
			emptied = true
		}
		if gone, ok := action.(k8stesting.DeleteAction); ok && gone.GetName() == accessAccount("left") && !emptied {
			t.Error("deleted before it was emptied")
		}
	}
}

// A cluster that takes only deletions, and one that refuses all of it.
func TestKeepAccessWhenChangesAreRefused(t *testing.T) {
	refuse := func(message string, verbs ...string) domain.KubernetesAccessState {
		c, tenant := testTenant(adminBinding(kubernetesAdminGroup), account("left", "u2"), adminBinding(accessAccount("left"), subjectOf("left")))
		for _, verb := range verbs {
			tenant.PrependReactor(verb, "*", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "y", errors.New(message))
			})
		}
		state, err := c.KeepAccess(context.Background(), "k8s-1", map[string]string{"left": ""})
		if len(state.Failures) > 0 && err == nil {
			t.Error("no error for the log")
		}
		return state
	}
	if state := refuse("etcdserver: mvcc: database space exceeded", "patch", "update", "create"); len(state.Failures) != 0 {
		t.Errorf("a full cluster: %v", state.Failures)
	}
	for message, want := range map[string]domain.KubernetesAccessFailure{
		"ValidatingAdmissionPolicy 'keep-rbac' with binding 'b' denied request: no": {Reason: "REFUSED", By: "keep-rbac"},
		`admission webhook "a.example.com" denied the request: no`:                  {Reason: "REFUSED", By: "a.example.com"},
		`failed calling webhook "a.example.com": timeout`:                           {Reason: "REFUSED", By: "a.example.com"},
		"etcdserver: request timed out":                                             {Reason: "UNREACHABLE"},
	} {
		if state := refuse(message, "patch", "delete"); state.Failures["left"] != want {
			t.Errorf("%s: %+v", message, state.Failures)
		}
	}
}

// The cluster takes the change and writes something else.
func TestKeepAccessWhenChangesAreUndone(t *testing.T) {
	open := adminBinding(kubernetesAdminGroup, group(kubernetesAdminGroup))
	for verb, objects := range map[string][]runtime.Object{"patch": {open}, "create": nil} {
		c, tenant := testTenant(objects...)
		tenant.PrependReactor(verb, "clusterrolebindings", func(k8stesting.Action) (bool, runtime.Object, error) { return true, open, nil })
		state, err := c.KeepAccess(context.Background(), "k8s-1", nil)
		if err == nil || state.AdminClosed || state.Failures[""].Reason != domain.KubernetesAccessRestored {
			t.Errorf("%s: %+v %v", verb, state, err)
		}
	}
}

// What is named like Fjord's own and is for somebody else is told, and what goes is named.
func TestKeepAccessTellsOfStrays(t *testing.T) {
	eve := map[string]any{"kind": "User", "name": "eve"}
	c, _ := testTenant(adminBinding(kubernetesAdminGroup), account("stays", "u1"), adminBinding(accessAccount("stays"), subjectOf("stays"), eve),
		adminBinding(accessAccount("ghost"), eve), adminBinding(accessAccount("old"), subjectOf("old")))
	state, err := c.KeepAccess(context.Background(), "k8s-1", map[string]string{"stays": "u1"})
	if err != nil {
		t.Fatal(err)
	}
	var others []string
	for _, grant := range state.Others {
		others = append(others, grant.Name+"="+strings.Join(grant.Subjects, ","))
	}
	slices.Sort(others)
	slices.Sort(state.Strays)
	if !slices.Equal(others, []string{"fjord-ghost-user=eve", "fjord-stays-user=eve"}) || !slices.Equal(state.Strays, []string{"fjord-ghost-user", "fjord-old-user"}) {
		t.Errorf("others %v, strays %v", others, state.Strays)
	}
}

// Big objects make a page longer than what is read of an answer.
func TestKeepAccessReadsSmallerPages(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("limit")+q.Get("continue"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		w.Header().Set("Content-Type", "application/json")
		next := "+"
		if q.Get("continue") != "" {
			next = ""
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"ServiceAccountList","metadata":{"continue":%q},"items":[{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"x","annotations":{"a":%q}}}]}`,
			next, strings.Repeat("a", limit*20000))
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, WrapTransport: func(next http.RoundTripper) http.RoundTripper { return tenantTransport{next} }})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	if err := eachOf(context.Background(), client.Resource(serviceAccounts), func(*unstructured.Unstructured) { found++ }); err != nil || found != 2 {
		t.Errorf("%d found: %v", found, err)
	}
	if !slices.Equal(asked, []string{"500", "250", "125", "125+"}) {
		t.Errorf("asked %v", asked)
	}
}

// After a restore there may be more than one page holds.
func TestKeepAccessReadsAllPages(t *testing.T) {
	c, tenant := testTenant(adminBinding(kubernetesAdminGroup), account("left", "u2"))
	pages := 0
	tenant.PrependReactor("list", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "ServiceAccountList"}}
		if pages++; pages < 30 { // the fake client does not say which page is asked for
			list.SetContinue("more")
		} else {
			list.Items = []unstructured.Unstructured{*account("left", "u2")}
		}
		return true, list, nil
	})
	state, err := c.KeepAccess(context.Background(), "k8s-1", nil)
	if err != nil || !slices.Equal(state.Removed, []string{"left"}) || state.AccountsUnknown {
		t.Errorf("%+v %v", state, err)
	}
}

// TestAccessForReal works on a real API server: FJORD_KUBERNETES_TEST_DIR holds admin.conf and super-admin.conf of an
// empty one that nobody else uses.
func TestAccessForReal(t *testing.T) {
	dir := os.Getenv("FJORD_KUBERNETES_TEST_DIR")
	if dir == "" {
		t.Skip("FJORD_KUBERNETES_TEST_DIR is not set")
	}
	ctx := context.Background()
	files := map[string][]byte{}
	for _, name := range []string{"admin.conf", "super-admin.conf"} {
		content, err := os.ReadFile(dir + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = content
	}
	c := testControlPlanes(&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "k8s-1-admin-kubeconfig", "namespace": "fjord-kubernetes"},
		"data": map[string]any{"admin.conf": base64.StdEncoding.EncodeToString(files["admin.conf"]),
			"super-admin.svc": base64.StdEncoding.EncodeToString(files["super-admin.conf"])}}})
	c.dial = dialTenant
	as := func(config []byte) dynamic.Interface {
		client, _, err := dialTenant(config)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	super := as(files["super-admin.conf"])
	can := func(client dynamic.Interface) bool {
		_, err := client.Resource(secrets).List(ctx, metav1.ListOptions{})
		if err != nil && !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	within := func(what string, limit time.Duration, client dynamic.Interface, want bool) {
		t.Helper()
		start := time.Now()
		for can(client) != want {
			if time.Since(start) > limit {
				t.Errorf("%s: can is not %v after %v", what, want, limit)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("%s: %v after %v", what, want, time.Since(start).Round(time.Millisecond))
	}
	issue := func(user, keep string) (dynamic.Interface, domain.KubernetesKubeconfig) {
		t.Helper()
		got, err := c.IssueKubeconfig(ctx, "k8s-1", user, keep)
		if err != nil {
			t.Fatal(err)
		}
		if days := time.Until(got.ExpiresAt).Hours() / 24; days < 89.9 || days > 90.1 {
			t.Errorf("%s ends in %.1f days", user, days)
		}
		return as(got.Content), got
	}
	keep := func(allowed map[string]string) domain.KubernetesAccessState {
		t.Helper()
		state, err := c.KeepAccess(ctx, "k8s-1", allowed)
		if err != nil && len(state.Failures) == 0 {
			t.Fatal(err)
		}
		return state
	}
	make := func(gvr schema.GroupVersionResource, o *unstructured.Unstructured) {
		t.Helper()
		if _, err := super.Resource(gvr).Create(ctx, o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	make(clusterRoleBindings, adminBinding(kubernetesAdminGroup, map[string]any{"apiGroup": rbacGroup, "kind": "Group", "name": kubernetesAdminGroup}))
	within("the administrator's certificate, as Kamaji makes it", 5*time.Second, as(files["admin.conf"]), true)
	keep(nil)
	within("the administrator's certificate", 5*time.Second, as(files["admin.conf"]), false)

	stays, first := issue("stays", "")
	left, second := issue("left", "")
	within("a member", 5*time.Second, stays, true)
	within("another", 5*time.Second, left, true)
	// Finalizers, as somebody could set them before leaving, do not put it off.
	for _, r := range []dynamic.ResourceInterface{super.Resource(clusterRoleBindings), super.Resource(serviceAccounts).Namespace(kubeSystem)} {
		if _, err := r.Patch(ctx, accessAccount("left"), "application/merge-patch+json", []byte(`{"metadata":{"finalizers":["example.com/x"]}}`), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if state := keep(map[string]string{"stays": first.AccountUID}); len(state.Failures) != 0 {
		t.Error(state.Failures)
	}
	within("who left, with finalizers", time.Second, left, false)
	within("who stays", time.Second, stays, true)
	if _, err := c.IssueKubeconfig(ctx, "k8s-1", "left", ""); !errors.Is(err, ErrAccessLeaving) {
		t.Errorf("while the earlier account goes: %v", err)
	}
	_ = second

	twice, same := issue("stays", first.AccountUID)
	if same.AccountUID != first.AccountUID {
		t.Error("the account was made anew")
	}
	within("a second file", time.Second, twice, true)
	within("the first file, still", time.Second, stays, true)
	renewed, again := issue("stays", "")
	within("the file from before a renewal", 15*time.Second, stays, false)
	within("the new file", 5*time.Second, renewed, true)

	// A policy that refuses it is named, and nothing of it is taken away.
	vap := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	make(vap, object("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", "", "keep-rbac", map[string]any{"spec": map[string]any{
		"failurePolicy": "Fail", "validations": []any{map[string]any{"expression": "false"}},
		"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{"", rbacGroup}, "apiVersions": []any{"*"},
			"operations": []any{"UPDATE", "DELETE"}, "resources": []any{"clusterrolebindings", "serviceaccounts"}}}}}}))
	vapb := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	make(vapb, object("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", "", "b", map[string]any{"spec": map[string]any{"policyName": "keep-rbac", "validationActions": []any{"Deny"}}}))
	var state domain.KubernetesAccessState
	third, _ := issue("third", "")
	for range 40 { // the policy takes a moment to count
		if state = keep(map[string]string{"stays": again.AccountUID}); state.Failures["third"].By != "" {
			break
		}
		third, _ = issue("third", "")
		time.Sleep(250 * time.Millisecond)
	}
	if got := state.Failures["third"]; got.Reason != domain.KubernetesAccessRefused || got.By != "keep-rbac" {
		t.Errorf("a policy refuses: %+v", state.Failures)
	}
	within("while the policy refuses", time.Second, third, true)
	if err := super.Resource(vapb).Delete(ctx, "b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if state = keep(map[string]string{"stays": again.AccountUID}); len(state.Failures) == 0 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	within("after the policy", time.Second, third, false)

	// A policy that puts the administrator back into what is written.
	admission := func(kind, name string, spec map[string]any) {
		t.Helper()
		plural := map[string]string{"MutatingAdmissionPolicy": "mutatingadmissionpolicies", "MutatingAdmissionPolicyBinding": "mutatingadmissionpolicybindings"}[kind]
		make(schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: plural}, object("admissionregistration.k8s.io/v1", kind, "", name, map[string]any{"spec": spec}))
	}
	admission("MutatingAdmissionPolicy", "put-back", map[string]any{
		"failurePolicy": "Fail", "reinvocationPolicy": "Never",
		"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{rbacGroup}, "apiVersions": []any{"*"},
			"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"clusterrolebindings"}, "resourceNames": []any{kubernetesAdminGroup}}}},
		"mutations": []any{map[string]any{"patchType": "JSONPatch", "jsonPatch": map[string]any{
			"expression": `[JSONPatch{op: "add", path: "/subjects", value: []},
				JSONPatch{op: "add", path: "/subjects/-", value: Object.subjects{apiGroup: "rbac.authorization.k8s.io", kind: "User", name: "kubernetes-admin"}}]`}}},
	})
	admission("MutatingAdmissionPolicyBinding", "put-back", map[string]any{"policyName": "put-back"})
	for range 40 { // it takes a moment to count, and then any change opens it
		_, err := super.Resource(clusterRoleBindings).Patch(ctx, kubernetesAdminGroup, "application/merge-patch+json", []byte(`{"metadata":{"labels":{"a":"b"}}}`), metav1.PatchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if can(as(files["admin.conf"])) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	within("with a policy that puts it back", 5*time.Second, as(files["admin.conf"]), true)
	if state, err := c.KeepAccess(ctx, "k8s-1", map[string]string{"stays": again.AccountUID}); err == nil || state.Failures[""].Reason != domain.KubernetesAccessRestored {
		t.Errorf("a policy puts it back: %+v %v", state.Failures, err)
	}
}

// The users of a cluster can make lists that cannot be read. Who is known still goes.
func TestKeepAccessWithoutLists(t *testing.T) {
	c, tenant := testTenant(adminBinding(kubernetesAdminGroup, group(kubernetesAdminGroup)), account("left", "u2"), adminBinding(accessAccount("left"), subjectOf("left")))
	tenant.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("too long") })
	state, err := c.KeepAccess(context.Background(), "k8s-1", map[string]string{"left": ""})
	if err == nil || !slices.Equal(state.Removed, []string{"left"}) || len(state.Failures) != 0 || !state.OthersUnknown || !state.AccountsUnknown {
		t.Errorf("%+v %v", state, err)
	}
	if admins, _ := tenant.Resource(clusterRoleBindings).Get(context.Background(), kubernetesAdminGroup, metav1.GetOptions{}); hasSubjects(admins) {
		t.Error("the administrator's certificate still works")
	}
}
