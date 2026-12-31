package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	imageCacheRoleLabel     = "fjord-cloud.io/role"
	imageCacheRole          = "image-cache"
	imageIDAnnotation       = "fjord-cloud.io/image-id"
	imageSourceAnnotation   = "fjord-cloud.io/source-url"
	bindImmediateAnnotation = "cdi.kubevirt.io/storage.bind.immediate.requested"
	// imageCacheVolumePrefix starts every cache volume's name (domain.ImageCacheVolumeName).
	imageCacheVolumePrefix = "image-"
)

var (
	dataVolumeGVR = schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}
	pvcGVR        = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
)

// BuildImageCacheDataVolume imports an image once into the cluster. VMs then clone it instead of downloading
// the URL. It is sized with domain.ImageCacheBytes; KubeVirt grows a VM's disk image to its machine type's size
// when the VM starts. Nothing ever runs on the cache, so it asks CDI to bind its volume immediately even on
// storage classes that wait for a consumer.
func BuildImageCacheDataVolume(namespace, storageClassName, accessMode string, image domain.Image) map[string]any {
	size := imageCacheBytes(image)
	if accessMode == "" {
		accessMode = "ReadWriteOnce"
	}
	return map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]any{
			"name":      domain.ImageCacheVolumeName(image.ID),
			"namespace": namespace,
			// Image IDs can exceed the 63-character limit of label values, so they go in annotations.
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": "fjord",
				imageCacheRoleLabel:            imageCacheRole,
			},
			"annotations": map[string]any{
				imageIDAnnotation:       image.ID,
				imageSourceAnnotation:   imageSourceKey(image),
				bindImmediateAnnotation: "true",
			},
		},
		"spec": map[string]any{
			"source": imageCacheSource(namespace, image),
			"pvc": map[string]any{
				"accessModes":      []any{accessMode},
				"resources":        map[string]any{"requests": map[string]any{"storage": formatBytes(size)}},
				"storageClassName": storageClassName,
			},
		},
	}
}

// imageCacheSource is where a cache is filled from: the image's URL, or the root disk snapshot it was made from.
func imageCacheSource(namespace string, image domain.Image) map[string]any {
	switch image.SourceKind {
	case domain.ImageSourceSnapshot:
		return map[string]any{"snapshot": map[string]any{"namespace": namespace, "name": SnapshotName(image.SourceSnapshotID)}}
	case domain.ImageSourceUpload:
		return map[string]any{"upload": map[string]any{}}
	}
	return map[string]any{"http": map[string]any{"url": image.SourceURL}}
}

// imageSourceKey tells a cache apart from one of an earlier image of the same name. A URL image's key is its
// URL, as it was before other sources existed, so caches made then still match.
func imageSourceKey(image domain.Image) string {
	switch image.SourceKind {
	case domain.ImageSourceSnapshot:
		return "snapshot:" + image.SourceSnapshotID
	case domain.ImageSourceUpload:
		// The ID comes from the name, so the time tells this registration from an earlier one of the same name.
		return "upload:" + image.ID + ":" + strconv.FormatInt(image.CreatedAt.UnixNano(), 10)
	}
	return image.SourceURL
}

// ImageSnapshotSource tells the image cache about the snapshot an image is filled from.
type ImageSnapshotSource interface {
	// SnapshotState reports whether the snapshot still exists, is ready to be copied, or has failed.
	SnapshotState(ctx context.Context, projectID, snapshotID string) (exists bool, ready bool, failed bool, err error)
}

// UploadActivity tells which image uploads this process is streaming now.
type UploadActivity interface {
	Active(imageID string) bool
}

// imageUploadBroken is the message of an image whose upload stopped before its file was sent.
const imageUploadBroken = domain.FailImageUploadBroken

// UploadStartWindow is how long a registered upload may wait for its file before it counts as abandoned.
const UploadStartWindow = 10 * time.Minute

// imageDataLost is the message of an image whose cache is gone with nothing left to fill it again from.
const imageDataLost = domain.FailImageDataLost

// ImageCacheStore is what the image cache needs from the database.
type ImageCacheStore interface {
	// ListImagesWithCache returns images of known size whose cache is to be built or is Ready.
	ListImagesWithCache(ctx context.Context) ([]domain.Image, error)
	// SetImageCacheState records state if the image still has the cache status in from. It reports false
	// when the image is gone or changed meanwhile, or when its project has no room for a first cache.
	SetImageCacheState(ctx context.Context, imageID string, from string, state domain.ImageCacheState) (bool, error)
	// ImageCacheVolumes returns the cache volume names of all existing images.
	ImageCacheVolumes(ctx context.Context) (map[string]bool, error)
	// SetImageProgress records how far the image registered at createdAt has been filled; nil clears it.
	SetImageProgress(ctx context.Context, imageID string, createdAt time.Time, progress *int) error
	// FailImageUpload fails the image registered at createdAt if it is still Uploading; it reports false otherwise.
	FailImageUpload(ctx context.Context, imageID string, createdAt time.Time, message string) (bool, error)
}

// ImageCache imports images into the cluster and tracks their caches.
type ImageCache struct {
	namespace        string
	storageClassName string
	accessMode       string
	applier          Applier
	reader           *StatusReader
	store            ImageCacheStore
	snapshots        ImageSnapshotSource
	uploads          UploadActivity
	started          time.Time
}

func NewImageCache(namespace, storageClassName, accessMode string, applier Applier, reader *StatusReader, store ImageCacheStore, snapshots ImageSnapshotSource) *ImageCache {
	return &ImageCache{namespace: namespace, storageClassName: storageClassName, accessMode: accessMode, applier: applier, reader: reader, store: store, snapshots: snapshots}
}

// WithUploads tells the cache which uploads are being streamed, and when this process started: an upload
// registered before then was cut off by the restart.
func (c *ImageCache) WithUploads(uploads UploadActivity, started time.Time) *ImageCache {
	c.uploads, c.started = uploads, started
	return c
}

// uploadAbandoned reports whether an Uploading image has nobody sending its file: it is not being streamed, and
// it was registered before this process started or long enough ago that its upload would have begun.
func (c *ImageCache) uploadAbandoned(image domain.Image) bool {
	if c.uploads != nil && c.uploads.Active(image.ID) {
		return false
	}
	return image.CreatedAt.Before(c.started) || time.Since(image.CreatedAt) > UploadStartWindow
}

// Run reconciles every interval until ctx ends. The API runs as a single replica, so one loop owns caches.
// Each pass has a deadline, so a hung API call delays caching instead of stopping it.
func (c *ImageCache) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := crash.Call("image cache", func() error { return c.ReconcileOnce(passCtx) })
		readonly.Round("image cache", err)
		if err != nil && ctx.Err() == nil {
			log.Printf("image cache: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ReconcileOnce moves every image's cache one step, then removes cache volumes no image owns.
func (c *ImageCache) ReconcileOnce(ctx context.Context) error {
	images, err := c.store.ListImagesWithCache(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, image := range images {
		if err := c.reconcileImage(ctx, image); err != nil {
			errs = append(errs, fmt.Errorf("image %s: %w", image.ID, err))
		}
	}
	if err := c.sweepOrphans(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *ImageCache) reconcileImage(ctx context.Context, image domain.Image) (err error) {
	defer crash.Into(&err, "image cache "+image.ID)
	uploading := image.Status == "Uploading"
	if uploading && c.uploadAbandoned(image) {
		failed, err := c.store.FailImageUpload(ctx, image.ID, image.CreatedAt, imageUploadBroken)
		if err != nil || !failed {
			return err // !failed: the upload finished after the images were listed, and its volume is the image's
		}
		return c.deleteVolume(ctx, image.CacheVolume)
	}
	if image.CacheStatus == "" {
		// An image registered before caching existed, or before its size was known: it stays usable (VMs download the
		// URL) while its cache is built in the background. That is recorded before a volume is made, as the project may
		// have no room for one; the image then stays as it is.
		image.CacheVolume, image.CacheStatus = domain.ImageCacheVolumeName(image.ID), domain.ImageCachePending
		saved, err := c.store.SetImageCacheState(ctx, image.ID, "", domain.ImageCacheState{CacheVolume: image.CacheVolume,
			CacheStatus: image.CacheStatus, Status: image.Status, StatusMessage: image.StatusMessage})
		if err != nil || !saved {
			return err
		}
	}
	from := domain.ImageCacheState{CacheVolume: image.CacheVolume, CacheStatus: image.CacheStatus, Status: image.Status, StatusMessage: image.StatusMessage}
	state := from
	fail := func(message string) {
		state.CacheStatus = domain.ImageCacheFailed
		state.StatusMessage = message
		// A new image cannot be used; a URL image that was already Ready keeps working by downloading its URL.
		// Any other image has only its cache.
		if state.Status == "Importing" || image.SourceKind != domain.ImageSourceURL {
			state.Status = "Failed"
		}
	}
	progress := image.Progress
	ready := func() {
		progress = nil
		state.CacheStatus = domain.ImageCacheReady
		// CDI may finish converting before the uploader records that the file was sent.
		if state.Status == "Importing" || state.Status == "Uploading" {
			state.Status, state.StatusMessage = "Ready", ""
		}
	}

	switch state.CacheStatus {
	case domain.ImageCacheReady:
		// VMs clone the cache's volume; if it is gone, import it again and let VMs download meanwhile.
		if _, err := c.reader.get(ctx, pvcGVR, state.CacheVolume); apierrors.IsNotFound(err) {
			state.CacheStatus = domain.ImageCachePending
			if image.SourceKind == domain.ImageSourceUpload {
				// The uploaded file is not kept anywhere else.
				fail(imageDataLost)
			} else if image.SourceKind == domain.ImageSourceSnapshot {
				// Only the snapshot can fill it again; without it the image is gone for good.
				if exists, _, _, err := c.snapshots.SnapshotState(ctx, image.ProjectID, image.SourceSnapshotID); err != nil {
					return err
				} else if !exists {
					fail(imageDataLost)
				} else {
					// No URL to download meanwhile: VMs wait until it is filled again.
					state.Status = "Importing"
				}
			}
		} else if err != nil {
			return err
		}
	case domain.ImageCacheImporting:
		dv, err := c.reader.get(ctx, dataVolumeGVR, state.CacheVolume)
		switch {
		case apierrors.IsNotFound(err):
			// CDI may remove a finished DataVolume and keep its volume.
			if bound, err := c.volumeBound(ctx, state.CacheVolume); err != nil {
				return err
			} else if bound {
				ready()
			} else {
				state.CacheStatus = domain.ImageCachePending
			}
		case err != nil:
			return err
		case dv.GetAnnotations()[imageSourceAnnotation] != imageSourceKey(image):
			// Left over from an earlier image of the same name: replace it.
			if err := c.deleteVolume(ctx, state.CacheVolume); err != nil {
				return err
			}
			state.CacheStatus = domain.ImageCachePending
		case statusField(dv, "phase") == "Succeeded":
			ready()
		case statusField(dv, "phase") == "Failed":
			fail(domain.FailImageImport)
			c.dropFailedImport(ctx, state.CacheVolume)
		case uploading:
			// The uploader records progress from the bytes it sends; CDI reports none, and no import events,
			// until the file is in.
		default:
			progress = dataVolumeProgress(dv)
			pvc, err := c.reader.get(ctx, pvcGVR, state.CacheVolume)
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			if apierrors.IsNotFound(err) {
				pvc = nil
			}
			events, err := c.reader.listImportEvents(ctx, state.CacheVolume, dv, pvc)
			if err != nil {
				return err
			}
			if failure := importFailure(events); failure != "" {
				fail(failure)
				// CDI retries a failed import forever otherwise.
				c.dropFailedImport(ctx, state.CacheVolume)
			}
		}
	}

	applied := false
	if state.CacheStatus == domain.ImageCachePending {
		existing, err := c.reader.get(ctx, dataVolumeGVR, state.CacheVolume)
		switch {
		case err == nil && existing.GetAnnotations()[imageSourceAnnotation] == imageSourceKey(image):
			state.CacheStatus = domain.ImageCacheImporting // already importing this image
		case err == nil:
			// A DataVolume of the same name from an earlier image: remove it and import on the next pass.
			if err := c.deleteVolume(ctx, state.CacheVolume); errors.Is(err, errNotACache) {
				fail(notACacheMessage(err))
			} else if err != nil {
				return err
			}
		case !apierrors.IsNotFound(err):
			return err
		default:
			if image.SourceKind == domain.ImageSourceSnapshot {
				if ready, err := c.snapshotReady(ctx, image, fail); err != nil {
					return err
				} else if !ready {
					break // waiting for the snapshot, or failed for want of it
				}
			}
			if err := c.onlyCacheNamed(ctx, state.CacheVolume); errors.Is(err, errNotACache) {
				// Its name will not come free by waiting: the image fails, saying why.
				fail(notACacheMessage(err))
				break
			} else if err != nil {
				return err
			}
			err := c.applier.Apply(ctx, BuildImageCacheDataVolume(c.namespace, c.storageClassName, c.accessMode, image))
			switch {
			case err == nil:
				state.CacheStatus, applied = domain.ImageCacheImporting, true
			case apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err):
				fail(domain.FailImageCacheNotCreated + err.Error())
			default:
				return err
			}
		}
	}

	if !sameProgress(progress, image.Progress) {
		if err := c.store.SetImageProgress(ctx, image.ID, image.CreatedAt, progress); err != nil {
			return err
		}
	}
	if state == from {
		return nil
	}
	saved, err := c.store.SetImageCacheState(ctx, image.ID, from.CacheStatus, state)
	if err != nil {
		return err
	}
	if !saved && applied {
		// The image was deleted (or changed) while its cache was being created; do not leave the import behind.
		return c.deleteVolume(ctx, state.CacheVolume)
	}
	return nil
}

// dropFailedImport deletes what a failed import left. The image is not looked at again, so neither is this.
func (c *ImageCache) dropFailedImport(ctx context.Context, name string) {
	err := c.deleteVolume(ctx, name)
	if err == nil {
		return
	}
	log.Printf("image cache: delete failed import %s: %v", name, err)
	if errors.Is(err, errNotACache) {
		err = readonly.Impossible(err)
	}
	readonly.Missed("delete failed import "+name, err)
}

// snapshotReady reports whether an image's snapshot can be copied now. A snapshot that is gone or failed fails
// the image through fail; a snapshot still being taken is waited for.
func (c *ImageCache) snapshotReady(ctx context.Context, image domain.Image, fail func(string)) (bool, error) {
	exists, ready, failed, err := c.snapshots.SnapshotState(ctx, image.ProjectID, image.SourceSnapshotID)
	switch {
	case err != nil:
		return false, fmt.Errorf("read snapshot %s: %w", image.SourceSnapshotID, err)
	case !exists:
		fail(domain.FailImageSnapshotGone)
		return false, nil
	case failed:
		fail(domain.FailImageSnapshotFailed)
		return false, nil
	}
	return ready, nil
}

// dataVolumeProgress reads a DataVolume's "42.5%" progress as a whole percentage, nil when it has none.
func dataVolumeProgress(dv *unstructured.Unstructured) *int {
	text := strings.TrimSuffix(statusField(dv, "progress"), "%")
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value < 0 || value > 100 {
		return nil
	}
	p := int(value)
	return &p
}

func sameProgress(a, b *int) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// volumeBound reports whether the cache's volume exists and is bound.
func (c *ImageCache) volumeBound(ctx context.Context, name string) (bool, error) {
	pvc, err := c.reader.get(ctx, pvcGVR, name)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return statusField(pvc, "phase") == "Bound", nil
}

// sweepOrphans deletes cache DataVolumes and volumes whose image no longer exists, for instance when the
// image was deleted while its cache was being created, or a cache delete failed.
func (c *ImageCache) sweepOrphans(ctx context.Context) error {
	owned, err := c.store.ImageCacheVolumes(ctx)
	if err != nil {
		return err
	}
	selector := v1.ListOptions{LabelSelector: imageCacheRoleLabel + "=" + imageCacheRole}
	var errs []error
	for _, gvr := range []schema.GroupVersionResource{dataVolumeGVR, pvcGVR} {
		list, err := c.reader.client.Resource(gvr).Namespace(c.namespace).List(ctx, selector)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, item := range list.Items {
			// CDI copies a cache's labels to the temporary volumes of a clone (tmp-pvc-<uid>,
			// tmp-source-pvc-<uid>); only volumes named as caches are ours to sweep.
			if strings.HasPrefix(item.GetName(), imageCacheVolumePrefix) && !owned[item.GetName()] {
				errs = append(errs, c.deleteVolume(ctx, item.GetName()))
			}
		}
	}
	return errors.Join(errs...)
}

// Delete removes an image's cache. VM disks cloned from it are independent volumes and stay.
func (c *ImageCache) Delete(ctx context.Context, imageID string) error {
	return c.deleteVolume(ctx, domain.ImageCacheVolumeName(imageID))
}

// deleteVolume removes a cache's DataVolume and its volume. The volume is deleted explicitly because CDI
// may already have removed a finished DataVolume, leaving the volume without an owner. Nothing is deleted unless
// whatever has the name is labelled an image cache.
func (c *ImageCache) deleteVolume(ctx context.Context, name string) error {
	if err := c.onlyCacheNamed(ctx, name); err != nil {
		return err
	}
	return errors.Join(
		c.applier.Delete(ctx, c.ref("cdi.kubevirt.io/v1beta1", "DataVolume", name)),
		c.applier.Delete(ctx, c.ref("v1", "PersistentVolumeClaim", name)),
	)
}

// notACacheMessage is what an image whose cache's name is another disk's says.
func notACacheMessage(err error) string {
	return domain.FailImageCacheNotCreated + err.Error() + "; another disk has its name"
}

// errNotACache is in the error of onlyCacheNamed.
var errNotACache = errors.New("is not an image cache; it is left as it is")

// onlyCacheNamed fails when a DataVolume or claim of this name is there and is not an image cache: a cache's name
// can be another disk's, as "image-<project>-<name>" is the root disk of a VM in a project called "image".
func (c *ImageCache) onlyCacheNamed(ctx context.Context, name string) error {
	for _, gvr := range []schema.GroupVersionResource{dataVolumeGVR, pvcGVR} {
		obj, err := c.reader.get(ctx, gvr, name)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if obj.GetLabels()[imageCacheRoleLabel] != imageCacheRole {
			return fmt.Errorf("%s %s: %w", gvr.Resource, name, errNotACache)
		}
	}
	return nil
}

func (c *ImageCache) ref(apiVersion, kind, name string) map[string]any {
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": c.namespace}}
}
