package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

var cacheVolumes = schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}

// diskCluster creates and deletes disks in a fake cluster.
type diskCluster struct {
	kubevirt.Applier
	client       dynamic.Interface
	beforeDelete func() // runs once, before the next deletion
}

func (c *diskCluster) Apply(ctx context.Context, object map[string]any) error {
	u := &unstructured.Unstructured{Object: object}
	_, err := c.client.Resource(cacheVolumes).Namespace(u.GetNamespace()).Create(ctx, u, v1.CreateOptions{})
	return err
}

func (c *diskCluster) Delete(ctx context.Context, object map[string]any) error {
	if before := c.beforeDelete; before != nil {
		c.beforeDelete = nil
		before()
	}
	u := &unstructured.Unstructured{Object: object}
	resource := cacheVolumes
	if u.GetKind() == "PersistentVolumeClaim" {
		resource = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	}
	err := c.client.Resource(resource).Namespace(u.GetNamespace()).Delete(ctx, u.GetName(), v1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// imageWorld is the image routes and the image cache on a real database and a fake cluster.
type imageWorld struct {
	*uploadFixture
	t       *testing.T
	db      *storepkg.Postgres
	cluster *diskCluster
	images  *kubevirt.ImageCache
	listed  func() // runs once, after the next list of images was read
}

type listingStore struct {
	*storepkg.Postgres
	listed *func()
}

func (s listingStore) ListImages(ctx context.Context, projectID string) ([]domain.Image, error) {
	images, err := s.Postgres.ListImages(ctx, projectID)
	if listed := *s.listed; listed != nil {
		*s.listed = nil
		listed()
	}
	return images, err
}

func newImageWorld(t *testing.T) *imageWorld {
	t.Helper()
	_, address := newTestDatabases(t).create(t, "")
	db, err := storepkg.NewPostgres(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.ApplySchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "web", "Web", ""); err != nil {
		t.Fatal(err)
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		cacheVolumes:                                        "DataVolumeList",
		{Version: "v1", Resource: "events"}:                 "EventList",
		{Version: "v1", Resource: "persistentvolumeclaims"}: "PersistentVolumeClaimList",
	})
	w := &imageWorld{uploadFixture: &uploadFixture{uploader: &fakeUploader{}}, t: t, db: db, cluster: &diskCluster{client: client}}
	uploads := NewUploadTable()
	w.images = kubevirt.NewImageCache("fjord-vms", "kv", "", w.cluster, kubevirt.NewStatusReader("fjord-vms", "kv", client), db, nil).
		WithUploads(uploads, time.Now().Add(-time.Hour))
	w.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: listingStore{db, &w.listed}, ImageCache: w.images,
		ImageUploader: w.uploader, ImageUploads: uploads, ImageUploadMaxBytes: 1 << 40})
	return w
}

// registerAgain registers an upload called "alpine" and has its cache made.
func (w *imageWorld) registerAgain(file []byte) (domain.Image, error) {
	rec, image := w.register(w.t, "/api/v1/projects/web/images", file, nil)
	if rec.Code != http.StatusCreated {
		return image, fmt.Errorf("register: %d %s", rec.Code, rec.Body.String())
	}
	// Two rounds: one may only clear away the cache of an earlier image of the name.
	return image, errors.Join(w.images.ReconcileOnce(context.Background()), w.images.ReconcileOnce(context.Background()))
}

func (w *imageWorld) delete(id string) {
	w.t.Helper()
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/projects/web/images/"+id, nil))
	if rec.Code != http.StatusNoContent {
		w.t.Errorf("delete: %d %s", rec.Code, rec.Body.String())
	}
}

// wantUploading checks that an image waits for its file and has the cache made for it.
func (w *imageWorld) wantUploading(image domain.Image) {
	w.t.Helper()
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/web/images", nil))
	var list struct{ Data []domain.Image }
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		w.t.Fatal(err)
	}
	found := false
	for _, now := range list.Data {
		if now.ID == image.ID {
			found = true
			if !now.CreatedAt.Equal(image.CreatedAt) || now.Status != "Uploading" || now.CacheStatus != domain.ImageCacheImporting {
				w.t.Errorf("the image is %s, cache %s: %q", now.Status, now.CacheStatus, now.StatusMessage)
			}
		}
	}
	if !found {
		w.t.Error("the image is gone")
	}
	cache, err := w.cluster.client.Resource(cacheVolumes).Namespace("fjord-vms").Get(context.Background(), image.CacheVolume, v1.GetOptions{})
	if err != nil {
		w.t.Errorf("its cache: %v", err)
		return
	}
	if want := fmt.Sprintf("upload:%s:%d", image.ID, image.CreatedAt.UnixNano()); cache.GetAnnotations()["fjord-cloud.io/source-url"] != want {
		w.t.Errorf("the cache is of %q, want %q", cache.GetAnnotations()["fjord-cloud.io/source-url"], want)
	}
}

// An image registered under the name of one being deleted keeps its own cache.
func TestImageRegisteredWhileItsNameIsDeleted(t *testing.T) {
	w := newImageWorld(t)
	file := qcow2File(1<<30, 1000)
	old, err := w.registerAgain(file)
	if err != nil {
		t.Fatal(err)
	}
	var image domain.Image
	w.cluster.beforeDelete = func() { image, err = w.registerAgain(file) }
	w.delete(old.ID)
	if err != nil { // the name is taken until the old image has gone, its cache first
		if !strings.Contains(err.Error(), "IMAGE_NAME_TAKEN") {
			t.Fatal(err)
		}
		if image, err = w.registerAgain(file); err != nil {
			t.Fatal(err)
		}
	}
	w.wantUploading(image)
}

// A stream that ends after its image was deleted leaves an image registered since under the same name alone.
func TestUploadEndsAfterItsNameWasRegisteredAgain(t *testing.T) {
	for name, sendErr := range map[string]error{"broken": errors.New("connection reset"), "whole": nil} {
		t.Run(name, func(t *testing.T) {
			w := newImageWorld(t)
			file := qcow2File(1<<30, 1000)
			old, err := w.registerAgain(file)
			if err != nil {
				t.Fatal(err)
			}
			var image domain.Image
			w.uploader.sendErr = sendErr
			w.uploader.during = func() {
				w.delete(old.ID)
				if image, err = w.registerAgain(file); err != nil {
					t.Error(err)
				}
			}
			w.put("/api/v1/projects/web/images/"+old.ID+"/upload", bytes.NewReader(file), int64(len(file)))
			w.wantUploading(image)
		})
	}
}

// A file that waits for the cluster while its image is deleted and the name registered again is not sent, and does not
// hold up the new image's.
func TestUploadWaitsWhileItsNameIsRegisteredAgain(t *testing.T) {
	w := newImageWorld(t)
	oldFile, newFile := qcow2File(1<<30, 1000), qcow2File(1<<30, 2000)
	old, err := w.registerAgain(oldFile)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/web/images/" + old.ID + "/upload"
	w.uploader.waiting = func() {
		w.uploader.waiting = nil
		w.delete(old.ID)
		image, err := w.registerAgain(newFile)
		if err != nil {
			t.Fatal(err)
		}
		if rec := w.put(path, bytes.NewReader(newFile), int64(len(newFile))); rec.Code != http.StatusNoContent {
			t.Errorf("the new file: %d %s", rec.Code, rec.Body.String())
			w.wantUploading(image)
		}
	}
	if rec := w.put(path, bytes.NewReader(oldFile), int64(len(oldFile))); rec.Code < 400 {
		t.Errorf("the old file: %d", rec.Code)
	}
	if !bytes.Equal(w.uploader.received, newFile) {
		t.Errorf("the image got %d bytes, want the %d of its own file", len(w.uploader.received), len(newFile))
	}
}

// A request that read its image before the name was registered again does not take the new image's turn to upload.
func TestUploadBeginsAfterItsNameWasRegisteredAgain(t *testing.T) {
	w := newImageWorld(t)
	file := qcow2File(1<<30, 1000)
	old, err := w.registerAgain(file)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/web/images/" + old.ID + "/upload"
	var image domain.Image
	w.listed = func() {
		w.delete(old.ID)
		if image, err = w.registerAgain(file); err != nil {
			t.Error(err)
		}
	}
	if rec := w.put(path, bytes.NewReader(file), int64(len(file))); rec.Code != http.StatusConflict || errorCode(t, rec) != "IMAGE_NOT_UPLOADING" {
		t.Errorf("the old request: %d %s", rec.Code, rec.Body.String())
	}
	w.wantUploading(image)
	if rec := w.put(path, bytes.NewReader(file), int64(len(file))); rec.Code != http.StatusNoContent {
		t.Errorf("the new image's file: %d %s", rec.Code, rec.Body.String())
	}
}
