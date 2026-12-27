package kubevirt

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// panickingImages panics while broken as the images are listed.
type panickingImages struct {
	ImageCacheStore
	broken bool
	rounds int
}

func (s *panickingImages) ListImagesWithCache(context.Context) ([]domain.Image, error) {
	if s.rounds++; s.broken {
		panic("broken list")
	}
	return nil, nil
}

func (s *panickingImages) ImageCacheVolumes(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}

// A round of the image cache that panics counts as failed, and the next comes at its time.
func TestTheImageCacheOutlivesAPanic(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable("image cache")
	defer readonly.Disable()
	const every = 50 * time.Millisecond
	for _, broken := range []bool{true, false} {
		store := &panickingImages{broken: broken}
		cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", &recordingApplier{}, NewStatusReader("fjord-vms", "kv", statusesClient()), store, fakeSnapshotSource{})
		ctx, cancel := context.WithTimeout(t.Context(), 3*every+every/2)
		cache.Run(ctx, every)
		cancel()
		if store.rounds < 2 || store.rounds > 5 {
			t.Errorf("broken %v: %d rounds in the time of 4", broken, store.rounds)
		}
		out.Reset()
		readonly.Summarize()
		if complete := strings.Contains(out.String(), "the list is complete"); complete == broken {
			t.Errorf("broken %v: %s", broken, &out)
		}
	}
}

// Everybody who waits for a shared listing that panics gets an error, not an empty list, which would say that the VMs
// are gone.
func TestAListingThatPanicsIsAnError(t *testing.T) {
	log.SetOutput(&bytes.Buffer{})
	defer log.SetOutput(os.Stderr)
	client := statusesClient()
	client.PrependReactor("list", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) { panic("broken list") })
	reader := NewStatusReader("fjord-vms", "kv", client)
	vms := []domain.VirtualMachine{{ID: "one", ProjectID: "platform", Status: "Running"}}
	failed := make(chan error, 4)
	for range cap(failed) {
		go func() {
			_, err := reader.VirtualMachineStatuses(context.Background(), "platform", vms)
			failed <- err
		}()
	}
	for range cap(failed) {
		if err := <-failed; err == nil || !strings.Contains(err.Error(), "broken list") {
			t.Errorf("got %v", err)
		}
	}
}

// A panic in one of several reads goes on in the goroutine that waits for them.
func TestAPanicInOneOfSeveralReadsIsTheCallers(t *testing.T) {
	defer func() {
		if value, _ := recover().(string); !strings.HasPrefix(value, "broken read\n") {
			t.Errorf("%q", value)
		}
	}()
	together(func() {}, func() { panic("broken read") })
}

type unreadableSnapshots struct{}

func (unreadableSnapshots) SnapshotState(context.Context, string, string) (bool, bool, bool, error) {
	return false, false, false, errors.New("no connection")
}

// A failed import that could not be deleted, and a snapshot that could not be read, keep the read-only list incomplete
// until a later round gets it done.
func TestWhatTheImageCacheFailsAtIsOnTheList(t *testing.T) {
	size := int64(1 << 30)
	image := domain.Image{ID: "a", ProjectID: "platform", Status: "Importing", CacheVolume: "image-a", VirtualSizeBytes: &size}
	failed, waiting := image, image
	failed.SourceURL, failed.CacheStatus = "https://example.com/a", domain.ImageCacheImporting
	waiting.SourceKind, waiting.SourceSnapshotID, waiting.CacheStatus = domain.ImageSourceSnapshot, "snap", domain.ImageCachePending
	for name, c := range map[string]struct {
		image     domain.Image
		snapshots ImageSnapshotSource
		objects   []runtime.Object
	}{
		"failed import": {failed, fakeSnapshotSource{}, []runtime.Object{cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", "image-a", "uid-a", imageSourceKey(failed), map[string]any{"phase": "Failed"})}},
		"snapshot":      {waiting, unreadableSnapshots{}, nil},
	} {
		var out bytes.Buffer
		log.SetOutput(&out)
		readonly.Enable("image cache")
		store := &fakeImageCacheStore{images: []domain.Image{c.image}}
		applier := &recordingApplier{deleteErrs: map[string]error{"DataVolume": errors.New("no connection")}, deleteErr: errors.New("no connection")}
		cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", statusesClient(c.objects...)), store, c.snapshots)
		round := func() string {
			readonly.Round("image cache", cache.ReconcileOnce(t.Context()))
			out.Reset()
			readonly.Summarize()
			return out.String()
		}
		if got := round(); !strings.Contains(got, "NOT complete") || !strings.Contains(got, "no connection") {
			t.Errorf("%s: %s", name, got)
		}
		if name == "failed import" && store.states["a"].CacheStatus != domain.ImageCacheFailed {
			t.Errorf("%s: %+v", name, store.states["a"])
		}
		applier.deleteErrs, applier.deleteErr = nil, nil
		cache.snapshots = fakeSnapshotSource{"snap": {exists: true}}
		if got := round(); !strings.Contains(got, "the list is complete") {
			t.Errorf("%s, once it works: %s", name, got)
		}
		readonly.Disable()
		log.SetOutput(os.Stderr)
	}
}
