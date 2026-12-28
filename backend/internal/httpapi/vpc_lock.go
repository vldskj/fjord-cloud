package httpapi

import (
	"context"
	"strings"
	"sync"
)

// vpcLocks serializes subnet and security group changes within one VPC. Creating or deleting a public subnet reads the VPC's
// public subnets and rewrites the VPC's egress routes from that list; two such requests running at once
// could each write a list missing the other's subnet, and the last writer would drop that subnet's route
// to the NAT gateway. Holding the lock from before the subnet is saved also makes save order equal
// provisioning order, so the NAT gateway's anchor (the earliest public subnet) is always provisioned first.
// The same type serializes changes of a VM, a volume or a snapshot. The API runs as a single replica, so an
// in-process lock is enough.
type vpcLocks struct {
	mu    sync.Mutex
	locks map[lockName]*usedLock
}

// usedLock is a lock that somebody holds or waits for; users counts them all, and the last one takes it out of the table.
type usedLock struct {
	sem   chan struct{}
	users int
}

// lockName says what a lock is for. Make one only with the functions below, so that everything that changes the same
// thing takes the same lock. VMs, volumes and snapshots go by their project as well.
type lockName struct{ kind, project, id string }

// vpcLock goes by the ID alone, as the loops know no more: take it only for a VPC that was read.
func vpcLock(id string) lockName { return lockName{kind: "vpc", id: id} }

// kubernetesAccessLock is for the accounts inside a Kubernetes cluster. The cluster's ID is enough: it is made at
// random, and the loop knows no more.
func kubernetesAccessLock(clusterID string) lockName {
	return lockName{kind: "kubernetes access", id: clusterID}
}

func vmLock(projectID, id string) lockName       { return lockName{"vm", projectID, id} }
func volumeLock(projectID, id string) lockName   { return lockName{"volume", projectID, id} }
func snapshotLock(projectID, id string) lockName { return lockName{"snapshot", projectID, id} }

// newVolumeLock and newSnapshotLock are held from before a volume or snapshot is recorded until it is in the cluster,
// and to delete one: deleting it in between would remove nothing from the cluster, and then the disk comes. Its ID is
// not known yet, so they go by its name. Nothing else is locked while holding one.
func newVolumeLock(projectID, name string) lockName {
	return lockName{"new volume", projectID, strings.TrimSpace(name)}
}

func newSnapshotLock(projectID, name string) lockName {
	return lockName{"new snapshot", projectID, strings.TrimSpace(name)}
}

// unlockUnless is deferred by what takes a lock for its caller: it lets the lock go when it was not handed over, also
// after a panic, which ends only the request.
func unlockUnless(handedOver *bool, unlock func()) {
	if !*handedOver {
		unlock()
	}
}

// lock waits for a lock and returns the function that releases it. It gives up when ctx ends, so a
// request whose client has gone does not queue behind a slow one.
func (v *vpcLocks) lock(ctx context.Context, name lockName) (func(), error) {
	v.mu.Lock()
	if v.locks == nil {
		v.locks = map[lockName]*usedLock{}
	}
	l, ok := v.locks[name]
	if !ok {
		l = &usedLock{sem: make(chan struct{}, 1)}
		v.locks[name] = l
	}
	l.users++
	v.mu.Unlock()
	select {
	case l.sem <- struct{}{}:
		return func() {
			<-l.sem
			v.leave(name, l)
		}, nil
	case <-ctx.Done():
		v.leave(name, l)
		return nil, ctx.Err()
	}
}

func (v *vpcLocks) leave(name lockName, l *usedLock) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if l.users--; l.users == 0 {
		delete(v.locks, name)
	}
}
