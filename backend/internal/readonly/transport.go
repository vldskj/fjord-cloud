package readonly

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
)

// Wrap makes every client of cfg read only while the mode is on. tenant is for a user's own cluster, whose names are
// quoted in the log.
func Wrap(cfg *rest.Config, tenant bool) *rest.Config {
	m := active()
	if m == nil {
		return cfg
	}
	cfg.ContentType, cfg.AcceptContentTypes = "application/json", "application/json" // which transport can read
	if tenant {
		cfg.RateLimiter = tenantTurns{flowcontrol.NewTokenBucketRateLimiter(cmp.Or(cfg.QPS, rest.DefaultQPS), cmp.Or(cfg.Burst, rest.DefaultBurst))}
	}
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		if tenant {
			next = tenantAnswers{next}
		}
		return transport{m, next, tenant}
	})
	return cfg
}

// tenantTurns marks requests that are not sent any more as the user's cluster used up their time. They get to no
// transport, so tenantAnswers does not see them.
type tenantTurns struct{ flowcontrol.RateLimiter }

func (t tenantTurns) Wait(ctx context.Context) error {
	if err := t.RateLimiter.Wait(ctx); err != nil {
		return Impossible(fmt.Errorf("no time left for the user's own cluster: %w", err))
	}
	return nil
}

// tenantAnswers marks what goes wrong in a user's cluster as such. It reads each answer to its end, as that can fail too.
type tenantAnswers struct{ next http.RoundTripper }

func (t tenantAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	status := metav1.Status{Reason: metav1.StatusReasonServiceUnavailable, Code: http.StatusServiceUnavailable}
	response, err := t.next.RoundTrip(r)
	if err == nil {
		defer response.Body.Close()
		var body []byte
		if body, err = io.ReadAll(response.Body); err == nil {
			if response.StatusCode < 400 {
				response.Body = io.NopCloser(bytes.NewReader(body))
				return response, nil
			}
			if json.Unmarshal(body, &status) != nil || status.Kind != "Status" {
				target := parsePath(r.URL.Path)
				status = apierrors.NewGenericServerResponse(response.StatusCode, r.Method, target.group(), target.name, "", 0, true).Status()
			}
			status.Code = int32(response.StatusCode)
		}
	}
	if err != nil {
		status.Message = err.Error()
	}
	if status.Details == nil {
		status.Details = &metav1.StatusDetails{}
	}
	status.Status = metav1.StatusFailure
	status.Message = "in the user's own cluster: " + status.Message
	status.Details.Causes = append(status.Details.Causes, metav1.StatusCause{Type: causeUsersCluster})
	return refuse(r, &apierrors.StatusError{ErrStatus: status})
}

// transport sends on what reads. A change it answers as the cluster would, and remembers what the object would be, so
// that whoever asked goes on to the next one.
type transport struct {
	mode   *mode
	next   http.RoundTripper
	tenant bool
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	target := parsePath(r.URL.Path)
	key := r.URL.Host + r.URL.Path
	switch target.sub {
	case "exec", "attach", "portforward", "console", "vnc": // which reach into something running, with GET too
		t.mode.note("call", "%s of %s", target.sub, t.name(target, nil))
		return nil, fmt.Errorf("read only: no %s", target.sub)
	}
	if r.Method == http.MethodGet && target.resource != "" && target.sub == "" {
		if target.name == "" {
			return t.list(r, target)
		}
		if object, ok := t.pretended(key); ok {
			return t.object(r, target, object, http.StatusOK)
		}
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return t.next.RoundTrip(r)
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	if target.sub != "" || target.resource == "" {
		t.mode.note("call", "%s of %s", target.sub, t.name(target, nil))
		return answer(r, http.StatusOK, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Success"})
	}
	if target.name == "" && r.Method == http.MethodDelete {
		t.mode.note("delete", "every %s with %q", t.name(target, nil), r.URL.Query().Get("labelSelector"))
		return answer(r, http.StatusOK, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Success"})
	}
	var sent map[string]any
	if r.Method != http.MethodDelete {
		if err := json.Unmarshal(body, &sent); err != nil {
			return nil, fmt.Errorf("read only: the body of %s %s is not JSON: %w", r.Method, r.URL.Path, err)
		}
	}
	if r.Method == http.MethodPost {
		metadata, _ := sent["metadata"].(map[string]any)
		if target.name, _ = metadata["name"].(string); target.name == "" {
			t.mode.note("create", "%s", t.name(target, sent))
			return answer(r, http.StatusCreated, sent)
		}
		key += "/" + target.name
	}
	now, found, failed, err := t.now(r, key, target)
	unread := ""
	if err == nil && failed != nil && failed.StatusCode == http.StatusForbidden && r.Method == http.MethodPost && target.api == "" && target.resource == "secrets" {
		// The API may make Secrets and neither get nor list them.
		failed.Body.Close()
		failed, unread = nil, ", unless there is one, which the API may not see"
	}
	if err != nil || failed != nil {
		return failed, err
	}
	switch r.Method {
	case http.MethodPost:
		if found {
			return refuse(r, apierrors.NewAlreadyExists(target.group(), target.name))
		}
		metadata := sent["metadata"].(map[string]any)
		metadata["uid"], metadata["resourceVersion"] = "read-only-"+target.name, "1"
		metadata["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
		t.mode.note("create", "%s%s", t.name(target, sent), unread)
		t.pretend(key, target, sent)
		return answer(r, http.StatusCreated, sent)
	case http.MethodDelete:
		if !found {
			return t.object(r, target, nil, 0)
		}
		t.mode.note("delete", "%s", t.name(target, now))
		t.pretend(key, target, nil)
		return answer(r, http.StatusOK, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Success"})
	case http.MethodPut, http.MethodPatch:
		if !found {
			return t.object(r, target, nil, 0)
		}
		wanted, filledIn := sent, false
		// An object that was read, changed and sent back has all its fields.
		metadata, _ := sent["metadata"].(map[string]any)
		_, whole := metadata["creationTimestamp"]
		if r.Method == http.MethodPatch {
			if kind := r.Header.Get("Content-Type"); kind != string(types.MergePatchType) {
				return nil, fmt.Errorf("read only: cannot tell what a patch of type %s would do to %s", kind, r.URL.Path)
			}
			wanted, whole = merge(now, sent), true
		} else if !whole {
			// The cluster fills in what its own kinds leave out, so a field that is not sent is no change there.
			filledIn = !strings.Contains(target.api, ".") || strings.HasSuffix(target.api, ".k8s.io")
		}
		if changes := differences(now, wanted, whole, filledIn, strings.HasSuffix(target.api, "kubeovn.io")); len(changes) > 0 {
			t.mode.note("change", "%s: %s", t.name(target, now), strings.Join(changes, "; "))
			t.pretend(key, target, wanted)
			return answer(r, http.StatusOK, wanted)
		}
		return answer(r, http.StatusOK, now)
	}
	return nil, fmt.Errorf("read only: %s %s is not allowed", r.Method, r.URL.Path)
}

// now is the object as the cluster has it, or would by now; failed is the answer when the cluster gives neither.
func (t transport) now(r *http.Request, key string, target target) (object map[string]any, found bool, failed *http.Response, err error) {
	if object, ok := t.pretended(key); ok {
		return object, object != nil, nil, nil
	}
	get := r.Clone(r.Context())
	get.Method, get.Body, get.ContentLength = http.MethodGet, nil, 0
	get.URL.RawQuery = ""
	if r.Method == http.MethodPost {
		get.URL = get.URL.JoinPath(target.name)
	}
	get.Header.Del("Content-Type")
	get.Header.Del("Content-Length")
	get.Header.Set("Accept", "application/json")
	response, err := t.next.RoundTrip(get)
	if err != nil {
		return nil, false, nil, err
	}
	switch response.StatusCode {
	case http.StatusOK:
		defer response.Body.Close()
		err := json.NewDecoder(response.Body).Decode(&object)
		return object, true, nil, err
	case http.StatusNotFound:
		response.Body.Close()
		return nil, false, nil, nil
	case http.StatusForbidden:
		// The API may list and patch some kinds that it may not get.
		response.Body.Close()
		return t.listed(get, target)
	}
	return nil, false, response, nil
}

// listed finds the object that get asks for in a list. What it returns is as for now.
func (t transport) listed(get *http.Request, target target) (object map[string]any, found bool, failed *http.Response, err error) {
	list := get.Clone(get.Context())
	list.URL.Path, list.URL.RawPath = strings.TrimSuffix(get.URL.Path, "/"+target.name), ""
	list.URL.RawQuery = url.Values{"fieldSelector": {"metadata.name=" + target.name}}.Encode()
	response, err := t.next.RoundTrip(list)
	if err != nil {
		return nil, false, nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, false, response, nil
	}
	defer response.Body.Close()
	var answer struct {
		APIVersion, Kind string
		Items            []map[string]any
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return nil, false, nil, err
	}
	for _, item := range answer.Items {
		if (&unstructured.Unstructured{Object: item}).GetName() == target.name {
			// Only the list says what its items are.
			item["apiVersion"], item["kind"] = answer.APIVersion, strings.TrimSuffix(answer.Kind, "List")
			return item, true, nil, nil
		}
	}
	return nil, false, nil, nil
}

// pretended is an object as it would be by now: nil when it would be gone.
type pretended struct {
	target target
	object map[string]any
}

func (t transport) pretended(key string) (map[string]any, bool) {
	t.mode.mu.Lock()
	defer t.mode.mu.Unlock()
	p, ok := t.mode.objects[key]
	return p.object, ok
}

func (t transport) pretend(key string, target target, object map[string]any) {
	t.mode.mu.Lock()
	defer t.mode.mu.Unlock()
	t.mode.objects[key] = pretended{target, object}
}

// list reads a list and puts in it what would be there by now.
func (t transport) list(r *http.Request, target target) (*http.Response, error) {
	ours := map[string]map[string]any{} // by namespace and name
	t.mode.mu.Lock()
	for key, p := range t.mode.objects {
		if strings.HasPrefix(key, r.URL.Host+"/") && p.target.api == target.api && p.target.resource == target.resource && (target.namespace == "" || target.namespace == p.target.namespace) {
			ours[p.target.namespace+"/"+p.target.name] = p.object
		}
	}
	t.mode.mu.Unlock()
	response, err := t.next.RoundTrip(r)
	if err != nil || response.StatusCode != http.StatusOK || len(ours) == 0 {
		return response, err
	}
	defer response.Body.Close()
	selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		return nil, err
	}
	var list map[string]any
	if err := json.NewDecoder(response.Body).Decode(&list); err != nil {
		return nil, err
	}
	was, _ := list["items"].([]any)
	items := []any{}
	for _, item := range was {
		u := unstructured.Unstructured{Object: item.(map[string]any)}
		if _, changed := ours[u.GetNamespace()+"/"+u.GetName()]; !changed {
			items = append(items, item)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ours)) {
		object := unstructured.Unstructured{Object: ours[name]}
		if object.Object != nil && selector.Matches(labels.Set(object.GetLabels())) {
			items = append(items, object.Object)
		}
	}
	list["items"] = items
	return answer(r, http.StatusOK, list)
}

func (t transport) object(r *http.Request, target target, object map[string]any, status int) (*http.Response, error) {
	if object == nil {
		return refuse(r, apierrors.NewNotFound(target.group(), target.name))
	}
	return answer(r, status, object)
}

func refuse(r *http.Request, err *apierrors.StatusError) (*http.Response, error) {
	status := err.Status()
	status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
	return answer(r, int(status.Code), status)
}

func answer(r *http.Request, status int, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, errors.New("read only: cannot write the answer")
	}
	return &http.Response{
		Status: http.StatusText(status), StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw)),
	}, nil
}

// target is what a path is about: /api/v1/... or /apis/<api>/<version>/..., then namespaces/<namespace> for what is in
// one, the resource, its name and a subresource.
type target struct{ api, namespace, resource, name, sub string }

func (t target) group() schema.GroupResource {
	return schema.GroupResource{Group: t.api, Resource: t.resource}
}

func parsePath(path string) target {
	var t target
	at := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(at) > 2 && at[0] == "api":
		at = at[2:]
	case len(at) > 3 && at[0] == "apis":
		t.api, at = at[1], at[3:]
	default:
		t.sub = path
		return t
	}
	if at[0] == "namespaces" && len(at) > 2 {
		t.namespace, at = at[1], at[2:]
	}
	t.resource = at[0]
	if len(at) > 1 {
		t.name = at[1]
	}
	if len(at) > 2 {
		t.sub = strings.Join(at[2:], "/")
	}
	return t
}

// name is how an object is called in the log: with our labels, which tell whose it is.
func (t transport) name(target target, object map[string]any) string {
	kind, _ := object["kind"].(string)
	if kind == "" {
		kind = target.resource
	}
	if t.tenant {
		return fmt.Sprintf("%q %q in a user's cluster", kind, target.name)
	}
	name := kind + " " + target.name
	metadata, _ := object["metadata"].(map[string]any)
	marks, _ := metadata["labels"].(map[string]any)
	var ours []string
	for _, label := range slices.Sorted(maps.Keys(marks)) {
		if short, ok := strings.CutPrefix(label, "fjord-cloud.io/"); ok {
			ours = append(ours, fmt.Sprintf("%s=%v", short, marks[label]))
		}
	}
	if len(ours) > 0 {
		name += " (" + strings.Join(ours, ", ") + ")"
	}
	return name
}

// merge is RFC 7386: a null takes a field away.
func merge(object, patch map[string]any) map[string]any {
	merged := maps.Clone(object)
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range patch {
		if value == nil {
			delete(merged, key)
			continue
		}
		if inner, ok := value.(map[string]any); ok {
			old, _ := merged[key].(map[string]any)
			value = merge(old, inner)
		}
		merged[key] = value
	}
	return merged
}

// differences lists the fields that change. Unless wanted is whole, controllers may have put labels and annotations on
// the object that it does not have; with filledIn the cluster sets any field that it leaves out. The values are only told with
// values set: they may be passwords.
func differences(now, wanted map[string]any, whole, filledIn, values bool) []string {
	var changes []string
	note := func(path string, a, b any) {
		if path == "spec.excludeIps" && reflect.DeepEqual(sorted(a), sorted(b)) { // a set
			return
		}
		if !values {
			changes = append(changes, path)
			return
		}
		changes = append(changes, fmt.Sprintf("%s: %s -> %s", path, short(a), short(b)))
	}
	var compare func(path string, a, b any, filledIn bool)
	compare = func(path string, a, b any, filledIn bool) {
		if empty(a) && empty(b) || reflect.DeepEqual(a, b) || filledIn && b == nil {
			return
		}
		if mapA, ok := a.(map[string]any); ok {
			if mapB, ok := b.(map[string]any); ok {
				keys := maps.Clone(mapA)
				maps.Copy(keys, mapB)
				for _, key := range slices.Sorted(maps.Keys(keys)) {
					if _, sent := mapB[key]; sent || !filledIn {
						compare(path+"."+key, mapA[key], mapB[key], filledIn)
					}
				}
				return
			}
		}
		if listA, ok := a.([]any); ok {
			if listB, ok := b.([]any); ok && filledIn && len(listA) == len(listB) {
				for i := range listA {
					compare(fmt.Sprintf("%s[%d]", path, i), listA[i], listB[i], filledIn)
				}
				return
			}
		}
		note(path, a, b)
	}
	keys := maps.Clone(now)
	maps.Copy(keys, wanted)
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		switch key {
		case "status", "apiVersion", "kind":
		case "metadata":
			a, _ := now[key].(map[string]any)
			b, _ := wanted[key].(map[string]any)
			for _, field := range []string{"annotations", "labels", "finalizers", "ownerReferences"} {
				compare(key+"."+field, a[field], b[field], !whole)
			}
		default:
			compare(key, now[key], wanted[key], filledIn)
		}
	}
	return changes
}

func sorted(list any) []string {
	var texts []string
	items, _ := list.([]any)
	for _, item := range items {
		texts = append(texts, fmt.Sprint(item))
	}
	slices.Sort(texts)
	return texts
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	case string:
		return v == ""
	case bool:
		return !v
	}
	return false
}

func short(v any) string {
	raw, _ := json.Marshal(v)
	if len(raw) > 400 {
		return string(raw[:400]) + "..."
	}
	return string(raw)
}
