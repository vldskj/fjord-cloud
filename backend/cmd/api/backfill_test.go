package main

import (
	"context"
	"errors"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
)

type fakeSizes struct {
	images []domain.Image
	sizes  map[string]int64
	states map[string]domain.ImageCacheState
}

func (f *fakeSizes) ListImagesWithoutVirtualSize(context.Context) ([]domain.Image, error) {
	return f.images, nil
}

func (f *fakeSizes) SetImageVirtualSize(_ context.Context, id string, size int64) error {
	f.sizes[id] = size
	return nil
}

func (f *fakeSizes) SetImageCacheState(_ context.Context, id, _ string, state domain.ImageCacheState) (bool, error) {
	f.states[id] = state
	return true, nil
}

type fakeProber map[string]error

func (f fakeProber) VirtualSize(_ context.Context, url string) (int64, error) { return 5, f[url] }

// An image that would not be registered today is not used either. One whose server is away stays as it is.
func TestBackfillFailsImagesThatAreNotTaken(t *testing.T) {
	db := &fakeSizes{sizes: map[string]int64{}, states: map[string]domain.ImageCacheState{}}
	prober := fakeProber{"format": imageprobe.ErrUploadFormat, "others": imageprobe.ErrOtherFiles, "away": imageprobe.ErrUnreachable, "unknown": errors.New("?")}
	for _, name := range []string{"fine", "format", "others", "away", "unknown"} {
		db.images = append(db.images, domain.Image{ID: name, SourceURL: name, Status: "Ready"})
	}
	backfillImageSizes(db, prober)
	if len(db.sizes) != 1 || db.sizes["fine"] != 5 {
		t.Errorf("sizes %v", db.sizes)
	}
	if len(db.states) != 2 || db.states["format"].Status != "Failed" || db.states["others"].StatusMessage == "" {
		t.Errorf("states %+v", db.states)
	}
}

type brokenProber struct{}

func (brokenProber) VirtualSize(_ context.Context, url string) (int64, error) {
	if url == "broken" {
		panic("broken image")
	}
	return 5, nil
}

func TestOneImageThatPanicsDoesNotHoldTheOthersUp(t *testing.T) {
	db := &fakeSizes{sizes: map[string]int64{}, images: []domain.Image{{ID: "one", SourceURL: "broken"}, {ID: "two", SourceURL: "fine"}}}
	backfillImageSizes(db, brokenProber{})
	if db.sizes["two"] != 5 {
		t.Errorf("sizes %v", db.sizes)
	}
}
