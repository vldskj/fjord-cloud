package kubevirt

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var storageClasses = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}

const (
	nfsDriver = "nfs.csi.k8s.io" // kubernetes-csi/csi-driver-nfs, whose parameters are server and share
	nfsPort   = "2049"
	// storageAnswerWait is how long the storage's server has to take a connection.
	storageAnswerWait = 2 * time.Second
)

// StorageClass returns where VMs' disks are made.
func (r *StatusReader) StorageClass(ctx context.Context) (domain.StorageClass, error) {
	object, err := r.client.Resource(storageClasses).Get(ctx, r.storageClassName, metav1.GetOptions{})
	if err != nil {
		return domain.StorageClass{}, err
	}
	return storageClassOf(object), nil
}

func storageClassOf(object *unstructured.Unstructured) domain.StorageClass {
	class := domain.StorageClass{Name: object.GetName(), Kind: domain.StorageOther}
	class.Driver, _, _ = unstructured.NestedString(object.Object, "provisioner")
	if class.Driver == nfsDriver {
		class.Kind = domain.StorageNFS
		class.Server, _, _ = unstructured.NestedString(object.Object, "parameters", "server")
		class.Path, _, _ = unstructured.NestedString(object.Object, "parameters", "share")
	}
	return class
}

// StorageAnswers says whether the server of VMs' disks takes a connection, or nil when that cannot be told: only that
// of NFS is known. One that does may still not read or write. No error names the server.
func (r *StatusReader) StorageAnswers(ctx context.Context) (*bool, error) {
	object, err := r.client.Resource(storageClasses).Get(ctx, r.storageClassName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	class := storageClassOf(object)
	if class.Server == "" {
		return nil, nil
	}
	port := nfsPort
	options, _, _ := unstructured.NestedStringSlice(object.Object, "mountOptions")
	for _, option := range options {
		for _, part := range strings.Split(option, ",") {
			if value, ok := strings.CutPrefix(part, "port="); ok && value != "0" {
				port = value
			}
		}
	}
	return answers(ctx, net.JoinHostPort(strings.Trim(class.Server, "[]"), port))
}

func answers(ctx context.Context, address string) (*bool, error) {
	connection, err := (&net.Dialer{Timeout: storageAnswerWait}).DialContext(ctx, "tcp", address)
	if err == nil {
		_ = connection.Close()
	}
	// The hosts, which mount it, may know a name that this pod does not.
	var lookup *net.DNSError
	var wrong *net.AddrError
	if errors.As(err, &lookup) || errors.As(err, &wrong) {
		return nil, errors.New("its server's address cannot be looked up from here")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err() // it was not given its time
	}
	answered := err == nil
	return &answered, nil
}
