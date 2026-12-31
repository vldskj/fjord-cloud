package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var storageClasses = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}

const (
	nfsDriver = "nfs.csi.k8s.io" // kubernetes-csi/csi-driver-nfs, whose parameters are server and share
	nfsPort   = "2049"
	// storageAnswerWait is how long the storage's server has to take a connection.
	storageAnswerWait = 2 * time.Second
	// storageReadWait is how long the cluster has to tell of the claims, and then of the classes.
	storageReadWait = 1500 * time.Millisecond
)

// Storages knows the storages that Fjord Cloud uses: the class VMs' disks are made in, and those of its own volumes.
type Storages struct {
	client  dynamic.Interface
	vmClass string
	claims  []claimKey

	// What was last read. Without the cluster it is still worth showing.
	mu      sync.Mutex
	volumes map[claimKey]sharedVolume
	known   map[string]storageClass
	// silent are the claims that were read and told of no storage, which the log has once.
	silent map[claimKey]bool
}

// claimKey is a volume claim.
type claimKey struct{ namespace, name string }

// sharedVolume is what a volume claim asked for, or got when that is more. The one of the lowest rank tells of its storage.
type sharedVolume struct {
	class string
	size  int64
	rank  int
}

type storageClass struct {
	domain.Storage
	port string // of the server
}

// NewStorages takes Fjord Cloud's own volume claims as "namespace/name,...", those that a pod always mounts first: they
// tell how full a storage is also while no VM is on. Empty is none.
func NewStorages(status *StatusReader, claims string) (*Storages, error) {
	s := &Storages{client: status.client, vmClass: status.storageClassName, volumes: map[claimKey]sharedVolume{}, known: map[string]storageClass{}, silent: map[claimKey]bool{}}
	for _, claim := range strings.Split(claims, ",") {
		if claim = strings.TrimSpace(claim); claim == "" {
			continue
		}
		namespace, name, _ := strings.Cut(claim, "/")
		if namespace == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("a volume claim must be namespace/name, not %q", claim)
		}
		s.claims = append(s.claims, claimKey{namespace, name})
	}
	return s, nil
}

// ownVolumes returns Fjord Cloud's own volumes. With an error, those that could not be read are as they last were.
func (s *Storages) ownVolumes(ctx context.Context) (map[claimKey]sharedVolume, error) {
	errs := make([]error, len(s.claims))
	reads := make([]func(), len(s.claims))
	for i, key := range s.claims {
		reads[i] = func() {
			claim, err := s.client.Resource(pvcGVR).Namespace(key.namespace).Get(ctx, key.name, metav1.GetOptions{})
			if err != nil {
				errs[i] = fmt.Errorf("volume claim %s/%s: %w", key.namespace, key.name, err)
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			volume, ok := volumeOf(claim, i)
			if ok {
				s.volumes[key] = volume
			} else if !s.silent[key] {
				why := "tells no size"
				if volume.class == "" {
					why = "has no storage class"
				}
				log.Printf("FJORD_STORAGE_CLAIMS: volume claim %s/%s %s, so its storage is not known", key.namespace, key.name, why)
			}
			s.silent[key] = !ok
		}
	}
	together(reads...)
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.volumes), errors.Join(errs...)
}

func volumeOf(claim *unstructured.Unstructured, rank int) (sharedVolume, bool) {
	class, _, _ := unstructured.NestedString(claim.Object, "spec", "storageClassName")
	size, _, _ := unstructured.NestedString(claim.Object, "spec", "resources", "requests", "storage")
	quantity, err := resource.ParseQuantity(size)
	bytes := quantity.Value()
	// A volume may be made bigger than was asked for.
	given, _, _ := unstructured.NestedString(claim.Object, "status", "capacity", "storage")
	if capacity, err := resource.ParseQuantity(given); err == nil {
		bytes = max(bytes, capacity.Value())
	}
	return sharedVolume{class, bytes, rank}, err == nil && class != ""
}

// Storages returns the storages, that of VMs' disks first and the others by name. They are there also with an error: as
// they last were, or with StorageUnread. Last are those of own volumes that were never read, by their claims.
func (s *Storages) Storages(ctx context.Context) ([]domain.Storage, error) {
	classes, err := s.classes(ctx)
	storages := make([]domain.Storage, len(classes))
	for i, class := range classes {
		storages[i] = class.Storage
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range s.claims {
		if _, read := s.volumes[key]; !read {
			storages = append(storages, domain.Storage{Kind: domain.StorageUnread, System: true, Claim: key.namespace + "/" + key.name})
		}
	}
	return storages, err
}

func (s *Storages) classes(ctx context.Context) ([]storageClass, error) {
	// Half of the time at the most for the claims: the classes are asked for after them.
	claimsCtx, cancel := context.WithTimeout(ctx, storageReadWait)
	defer cancel()
	volumes, volumesErr := s.ownVolumes(claimsCtx)
	system := map[string]bool{}
	for _, volume := range volumes {
		system[volume.class] = true
	}
	names := []string{s.vmClass}
	for _, name := range slices.Sorted(maps.Keys(system)) {
		if name != s.vmClass {
			names = append(names, name)
		}
	}
	classes, errs, reads := make([]storageClass, len(names)), make([]error, len(names)), make([]func(), len(names))
	classesCtx, cancel := context.WithTimeout(ctx, storageReadWait)
	defer cancel()
	for i, name := range names {
		reads[i] = func() {
			object, err := s.client.Resource(storageClasses).Get(classesCtx, name, metav1.GetOptions{})
			s.mu.Lock()
			defer s.mu.Unlock()
			if err == nil {
				s.known[name] = storageClassOf(object)
			} else {
				errs[i] = fmt.Errorf("storage class %s: %w", name, err)
			}
			class, ok := s.known[name]
			if !ok {
				class.Name, class.Kind = name, domain.StorageUnread
			}
			class.VMDisks, class.System = name == s.vmClass, system[name]
			classes[i] = class
		}
	}
	together(reads...)
	return classes, errors.Join(append(errs, volumesErr)...)
}

// storageClassOf has the parameters of the NFS driver only: those of others may be anything, also what is secret.
func storageClassOf(object *unstructured.Unstructured) storageClass {
	class := storageClass{Storage: domain.Storage{Name: object.GetName(), Kind: domain.StorageOther}, port: nfsPort}
	class.Driver, _, _ = unstructured.NestedString(object.Object, "provisioner")
	if class.Driver != nfsDriver {
		return class
	}
	class.Kind = domain.StorageNFS
	class.Server, _, _ = unstructured.NestedString(object.Object, "parameters", "server")
	class.Path, _, _ = unstructured.NestedString(object.Object, "parameters", "share")
	options, _, _ := unstructured.NestedStringSlice(object.Object, "mountOptions")
	for _, option := range options {
		for _, part := range strings.Split(option, ",") {
			if value, ok := strings.CutPrefix(part, "port="); ok && value != "0" {
				class.port = value
			}
		}
	}
	return class
}

// Answers says of each storage whether its server takes a connection. Those of which that cannot be told are not in it:
// only the server of NFS is known. One that does may still not read or write. unread says why, by storage, and never
// names the server.
func (s *Storages) Answers(ctx context.Context) (answered map[string]bool, unread map[string]error) {
	classes, err := s.classes(ctx)
	answered, unread = map[string]bool{}, map[string]error{}
	if err != nil {
		unread["storages"] = err
	}
	var mu sync.Mutex
	var asks []func()
	for _, class := range classes {
		if class.Server == "" {
			continue
		}
		asks = append(asks, func() {
			answer, err := answers(ctx, net.JoinHostPort(strings.Trim(class.Server, "[]"), class.port))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				unread[class.Name] = err
			} else {
				answered[class.Name] = answer
			}
		})
	}
	together(asks...)
	return answered, unread
}

func answers(ctx context.Context, address string) (bool, error) {
	connection, err := (&net.Dialer{Timeout: storageAnswerWait}).DialContext(ctx, "tcp", address)
	if err == nil {
		_ = connection.Close()
	}
	// The hosts, which mount it, may know a name that this pod does not.
	var lookup *net.DNSError
	var wrong *net.AddrError
	if errors.As(err, &lookup) || errors.As(err, &wrong) {
		return false, errors.New("its server's address cannot be looked up from here")
	}
	if ctx.Err() != nil {
		return false, ctx.Err() // it was not given its time
	}
	return err == nil, nil
}
