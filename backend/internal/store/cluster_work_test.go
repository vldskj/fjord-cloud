package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// deletion deletes one thing; inCluster runs where the cluster deletes it, or is looked at.
type deletion func(ctx context.Context, inCluster func()) error

// deletions makes one thing of each kind whose deletion waits for the cluster with a transaction open.
func deletions(ctx context.Context, db *Postgres) map[string]func(name string) (deletion, error) {
	return map[string]func(name string) (deletion, error){
		"image": func(name string) (deletion, error) {
			i, err := db.CreateImage(ctx, "web", domain.CreateImageInput{Name: name, OSType: "linux", SourceURL: "https://example.com/a.img"})
			return func(ctx context.Context, inCluster func()) error {
				return db.DeleteImage(ctx, "web", i.ID, i.CreatedAt, inCluster)
			}, err
		},
		"volume": func(name string) (deletion, error) {
			v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: name, SizeGiB: 1})
			return func(ctx context.Context, inCluster func()) error {
				return db.DeleteVolume(ctx, "web", v.ID, func(domain.Volume) error { inCluster(); return nil })
			}, err
		},
		"snapshot": func(name string) (deletion, error) {
			v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: "of-" + name, SizeGiB: 1})
			if err != nil {
				return nil, err
			}
			s, err := db.CreateSnapshot(ctx, "web", name, v)
			return func(ctx context.Context, inCluster func()) error {
				return db.DeleteSnapshot(ctx, "web", s.ID, func(domain.Snapshot) error { inCluster(); return nil })
			}, err
		},
		"project": func(name string) (deletion, error) {
			_, err := db.CreateProject(ctx, name, name, "")
			return func(ctx context.Context, inCluster func()) error {
				_, err := db.DeleteProject(ctx, name, func() error { inCluster(); return nil })
				return err
			}, err
		},
	}
}

// However many things are being deleted from a cluster that does not answer, the database answers other requests.
func TestDeletionsLeaveConnections(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	many := int(db.pool.Config().MaxConns) + 2
	for kind, create := range deletions(ctx, db) {
		t.Run(kind, func(t *testing.T) {
			var removes []deletion
			for i := range many {
				remove, err := create(fmt.Sprintf("%s%d", kind, i))
				if err != nil {
					t.Fatal(err)
				}
				removes = append(removes, remove)
			}
			answers, begun := make(chan struct{}), make(chan struct{}, many)
			var wg sync.WaitGroup
			for _, remove := range removes {
				wg.Go(func() {
					if err := remove(ctx, func() { begun <- struct{}{}; <-answers }); err != nil {
						t.Error(err)
					}
				})
			}
			<-begun
			time.Sleep(300 * time.Millisecond) // the others get as far as they can
			soon, cancel := context.WithTimeout(ctx, 20*time.Second)
			if _, err := db.ListImages(soon, "web"); err != nil {
				t.Errorf("with %d deletions under way: %v", len(begun)+1, err)
			}
			cancel()
			close(answers)
			wg.Wait()
		})
	}
}

// A deletion that finds no room beside the others gives up after a while, and can be asked for again.
func TestDeletionsDoNotWaitForEver(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	for kind, create := range deletions(ctx, db) {
		t.Run(kind, func(t *testing.T) {
			db.clusterWait = 50 * time.Millisecond
			remove, err := create(kind)
			if err != nil {
				t.Fatal(err)
			}
			for range cap(db.inCluster) {
				db.inCluster <- struct{}{}
			}
			answered := make(chan error, 1)
			go func() { answered <- remove(ctx, func() { t.Error("deleted from the cluster") }) }()
			select {
			case err = <-answered:
			case <-time.After(20 * time.Second):
				err = fmt.Errorf("no answer")
			}
			for range cap(db.inCluster) {
				<-db.inCluster
			}
			if !errors.Is(err, ErrClusterBusy) {
				t.Fatal(err)
			}
			if err := remove(ctx, func() {}); err != nil {
				t.Errorf("again: %v", err)
			}
		})
	}
}

// What has gone from the cluster goes from the database too, also when whoever asked has left meanwhile.
func TestDeletionsFinishWithoutTheClient(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	for kind, create := range deletions(ctx, db) {
		t.Run(kind, func(t *testing.T) {
			remove, err := create(kind)
			if err != nil {
				t.Fatal(err)
			}
			client, leave := context.WithCancel(ctx)
			defer leave()
			if err := remove(client, leave); err != nil {
				t.Error(err)
			}
			if err := remove(ctx, func() { t.Error("it is still there") }); err == nil {
				t.Error("deleted twice")
			}
		})
	}
}
