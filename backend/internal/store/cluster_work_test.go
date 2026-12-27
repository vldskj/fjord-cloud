package store

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// However many disks are being deleted from a cluster that does not answer, the database answers other requests.
func TestDeletionsLeaveConnections(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	many := int(db.pool.Config().MaxConns) + 2
	kinds := map[string]func(name string) (remove func(inCluster func()) error, err error){
		"image": func(name string) (func(func()) error, error) {
			i, err := db.CreateImage(ctx, "web", domain.CreateImageInput{Name: name, OSType: "linux", SourceURL: "https://example.com/a.img"})
			return func(inCluster func()) error { return db.DeleteImage(ctx, "web", i.ID, i.CreatedAt, inCluster) }, err
		},
		"volume": func(name string) (func(func()) error, error) {
			v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: name, SizeGiB: 1})
			return func(inCluster func()) error {
				return db.DeleteVolume(ctx, "web", v.ID, func(domain.Volume) error { inCluster(); return nil })
			}, err
		},
		"snapshot": func(name string) (func(func()) error, error) {
			v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: "of-" + name, SizeGiB: 1})
			if err != nil {
				return nil, err
			}
			s, err := db.CreateSnapshot(ctx, "web", name, v)
			return func(inCluster func()) error {
				return db.DeleteSnapshot(ctx, "web", s.ID, func(domain.Snapshot) error { inCluster(); return nil })
			}, err
		},
	}
	for kind, create := range kinds {
		t.Run(kind, func(t *testing.T) {
			var removes []func(func()) error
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
					if err := remove(func() { begun <- struct{}{}; <-answers }); err != nil {
						t.Error(err)
					}
				})
			}
			<-begun
			time.Sleep(300 * time.Millisecond) // the others get as far as they can
			soon, cancel := context.WithTimeout(ctx, 2*time.Second)
			if _, err := db.ListImages(soon, "web"); err != nil {
				t.Errorf("with %d deletions under way: %v", len(begun)+1, err)
			}
			cancel()
			close(answers)
			wg.Wait()
		})
	}
}
