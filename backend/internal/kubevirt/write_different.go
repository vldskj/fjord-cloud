package kubevirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// appliedHashAnnotation has a hash of the whole object as ApplyIfDifferent wrote it. An object that another version
// wrote may have fields that this one does not know of, which a comparison field by field does not show.
const appliedHashAnnotation = "fjord-cloud.io/applied-hash"

// covers says whether an object of the cluster has everything in want. What only live has does not count, as the
// cluster fills in defaults; lists must have the same length. As in a merge patch, a null in want is a field that is
// not there.
func covers(live, want any) (bool, error) {
	var plain [2]any // as JSON has them, where all numbers are alike
	for i, v := range []any{live, want} {
		raw, err := json.Marshal(v)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(raw, &plain[i]); err != nil {
			return false, err
		}
	}
	return coversPlain(plain[0], plain[1]), nil
}

func coversPlain(live, want any) bool {
	switch want := want.(type) {
	case nil:
		return live == nil
	case map[string]any:
		fields, _ := live.(map[string]any)
		for name, w := range want {
			if !coversPlain(fields[name], w) {
				return false
			}
		}
		return fields != nil || len(want) == 0
	case []any:
		items, _ := live.([]any)
		if len(items) != len(want) {
			return false
		}
		for i := range want {
			if !coversPlain(items[i], want[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(live, want)
	}
}

func (a *DynamicApplier) ApplyIfDifferent(ctx context.Context, resource map[string]any) error {
	raw, err := json.Marshal(resource)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	obj := (&unstructured.Unstructured{Object: resource}).DeepCopy()
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[appliedHashAnnotation] = hex.EncodeToString(hash[:8])
	obj.SetAnnotations(annotations)
	if same, err := a.isAlready(ctx, obj.Object); err != nil && !apierrors.IsNotFound(err) || same {
		return err
	}
	return a.Apply(ctx, obj.Object)
}

func (a *DynamicApplier) PatchIfDifferent(ctx context.Context, resource map[string]any) error {
	if same, err := a.isAlready(ctx, resource); err != nil || same {
		return err
	}
	return a.Patch(ctx, resource)
}

// isAlready says whether the cluster's object of the same name has everything in resource and stays.
func (a *DynamicApplier) isAlready(ctx context.Context, resource map[string]any) (bool, error) {
	if a == nil || a.client == nil {
		return false, fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return false, err
	}
	obj := &unstructured.Unstructured{Object: resource}
	var client dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		client = a.client.Resource(gvr).Namespace(obj.GetNamespace())
	}
	live, err := client.Get(ctx, obj.GetName(), v1.GetOptions{})
	if err != nil || live.GetDeletionTimestamp() != nil {
		return false, err
	}
	return covers(live.Object, resource)
}
