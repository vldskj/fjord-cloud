package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestDeleteImageSeenBefore(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	in := domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.img"}
	for what, f := range map[string]struct {
		create func() (domain.Image, error)
		remove func(id string, createdAt time.Time) error
	}{
		"project": {func() (domain.Image, error) { return db.CreateImage(ctx, "web", in) },
			func(id string, at time.Time) error { return db.DeleteImage(ctx, "web", id, at, nil) }},
		"public": {func() (domain.Image, error) { return db.CreatePublicImage(ctx, in) },
			func(id string, at time.Time) error { return db.DeletePublicImage(ctx, id, at, nil) }},
	} {
		create := func() domain.Image {
			t.Helper()
			image, err := f.create()
			if err != nil {
				t.Fatal(what, err)
			}
			// As the console has it, which sends back what it read.
			text, _ := json.Marshal(image.CreatedAt)
			if err := json.Unmarshal(text, &image.CreatedAt); err != nil {
				t.Fatal(err)
			}
			return image
		}
		old := create()
		if err := f.remove(old.ID, old.CreatedAt); err != nil {
			t.Error(what, err)
		}
		next := create()
		if next.ID != old.ID {
			t.Fatalf("%s: %s after %s", what, next.ID, old.ID)
		}
		if err := f.remove(old.ID, old.CreatedAt); !errors.Is(err, ErrRecreated) {
			t.Errorf("%s: the new one for the old: %v", what, err)
		}
		if err := f.remove(next.ID, time.Time{}); err != nil {
			t.Errorf("%s: whichever: %v", what, err)
		}
	}
}
