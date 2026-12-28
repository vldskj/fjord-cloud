package kubevirt

import (
	"context"
	"fmt"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// storageShares has every share the disks' storage class has named since the start: disks made before it changed stay
// where they are.
type storageShares struct {
	mu    sync.Mutex
	known []domain.StorageShare
	read  bool // the class was read once, or there is none
}

// StorageShares returns where the disks are kept, as last read, and whether that was ever read; it does not ask the
// cluster.
func (r *StatusReader) StorageShares() (shares []domain.StorageShare, known bool) {
	r.shares.mu.Lock()
	defer r.shares.mu.Unlock()
	return slices.Clone(r.shares.known), r.shares.read
}

// lookAtStorage reads the share that the storage class of the disks names, as the NFS driver has it.
func (r *StatusReader) lookAtStorage(ctx context.Context) error {
	if r.storageClassName == "" {
		r.sawShare(domain.StorageShare{})
		return nil
	}
	class, err := r.client.Resource(schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}).
		Get(ctx, r.storageClassName, v1.GetOptions{})
	if apierrors.IsNotFound(err) {
		r.sawShare(domain.StorageShare{})
		return nil
	}
	if err != nil {
		return fmt.Errorf("read storage class %s: %w", r.storageClassName, err)
	}
	server, _, _ := unstructured.NestedString(class.Object, "parameters", "server")
	path, _, _ := unstructured.NestedString(class.Object, "parameters", "share")
	r.sawShare(domain.StorageShare{Server: server, Share: path})
	return nil
}

// sawShare remembers a share; one without a server is none.
func (r *StatusReader) sawShare(share domain.StorageShare) {
	r.shares.mu.Lock()
	defer r.shares.mu.Unlock()
	r.shares.read = true
	if share.Server != "" && !slices.Contains(r.shares.known, share) {
		r.shares.known = append(r.shares.known, share)
	}
}
