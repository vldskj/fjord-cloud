package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// ImageUploader sends an uploaded image's file into its cache DataVolume.
type ImageUploader interface {
	// WaitUploadReady waits until the DataVolume made for the image takes a file.
	WaitUploadReady(ctx context.Context, image domain.Image) error
	// Send streams size bytes of body into the DataVolume made for the image, and into no other.
	Send(ctx context.Context, image domain.Image, body io.Reader, size int64) error
}

const (
	uploadBroken   = domain.FailImageUploadBroken
	uploadMismatch = domain.FailImageUploadMismatch
	// progressEvery is how often an upload's progress is written to the database.
	progressEvery = 2 * time.Second
)

// expectedUpload is what a registration told about the file that follows: its first bytes and its size.
type expectedUpload struct {
	createdAt time.Time // of the image; one registered later under the same ID has another
	header    []byte
	size      int64
	seq       uint64 // which registration, when an image is registered again under the same ID
	at        time.Time
}

// activeUpload is a stream that runs: of which registration, and how to stop it.
type activeUpload struct {
	seq  uint64
	stop func()
}

// UploadTable remembers the uploads this process registered and which of them are being streamed. The API
// runs as a single replica, so an upload registered elsewhere, or before a restart, is not in it.
type UploadTable struct {
	mu       sync.Mutex
	expected map[string]expectedUpload
	active   map[string]activeUpload
	seq      uint64
	now      func() time.Time
}

func NewUploadTable() *UploadTable {
	return &UploadTable{expected: map[string]expectedUpload{}, active: map[string]activeUpload{}, now: time.Now}
}

// Expect records a registered upload's file. A stream of an earlier registration under the same ID is stopped: its image
// is gone.
func (t *UploadTable) Expect(imageID string, createdAt time.Time, header []byte, size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	// A file that has not come by the end of the start window never will: the image cache has failed it, or the
	// image was deleted.
	for id, want := range t.expected {
		if _, active := t.active[id]; !active && now.Sub(want.at) > kubevirt.UploadStartWindow {
			delete(t.expected, id)
		}
	}
	if earlier, ok := t.active[imageID]; ok {
		earlier.stop()
		delete(t.active, imageID)
	}
	t.seq++
	t.expected[imageID] = expectedUpload{createdAt: createdAt, header: header, size: size, seq: t.seq, at: now}
}

// Begin starts streaming the upload of the image registered at createdAt. ok is false when this process did not register
// it, or its ID is another image's by now; busy when it is already being streamed. stop is called when the ID is registered again meanwhile.
func (t *UploadTable) Begin(imageID string, createdAt time.Time, stop func()) (want expectedUpload, ok bool, busy bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, active := t.active[imageID]; active {
		return expectedUpload{}, false, true
	}
	want, ok = t.expected[imageID]
	ok = ok && want.createdAt.Equal(createdAt)
	if ok {
		t.active[imageID] = activeUpload{want.seq, stop}
	}
	return want, ok, false
}

// End forgets the upload began as want once its stream is over, whether it succeeded or not: it is never
// streamed again. A registration made meanwhile under the same ID stays.
func (t *UploadTable) End(imageID string, want expectedUpload) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[imageID].seq == want.seq {
		delete(t.active, imageID)
	}
	if t.expected[imageID].seq == want.seq {
		delete(t.expected, imageID)
	}
}

// Active reports whether an upload is being streamed now.
func (t *UploadTable) Active(imageID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, active := t.active[imageID]
	return active
}

// registerUpload stores an image whose file the browser sends next. projectID nil registers a public image.
func registerUpload(w http.ResponseWriter, r *http.Request, deps Dependencies, store Store, projectID *string, request imageRequest) {
	if deps.ImageUploader == nil || deps.ImageUploads == nil {
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_UNAVAILABLE", "image uploads need the cluster")
		return
	}
	if refuseWithoutUploadRoom(w, r) {
		return
	}
	header, err := base64.StdEncoding.DecodeString(request.Header)
	if strings.TrimSpace(request.Name) == "" || strings.TrimSpace(request.FileName) == "" || request.FileBytes <= 0 || err != nil ||
		len(header) == 0 || int64(len(header)) != min(request.FileBytes, imageprobe.HeaderLen) {
		writeError(w, http.StatusBadRequest, "INVALID_IMAGE_REQUEST", "name, fileName, fileBytes and the file's first bytes (header) are required")
		return
	}
	if deps.ImageUploadMaxBytes > 0 && request.FileBytes > deps.ImageUploadMaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "IMAGE_TOO_LARGE", "the file is larger than uploads may be")
		return
	}
	size, err := imageprobe.ReadHeader(header, request.FileBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "IMAGE_FORMAT_UNSUPPORTED", "upload qcow2, raw or iso files")
		return
	}
	// The disk a qcow2 claims becomes the size of the image's volume, whatever the file's own size: it may be
	// no larger than a VM's root disk may be, since no VM could be made from it otherwise.
	largest, err := largestRootDiskBytes(r.Context(), store)
	if err != nil {
		log.Printf("register upload %q: root disk sizes: %v", request.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	if domain.ImageCacheBytes(domain.MinRootDiskBytes(size)) > largest {
		writeError(w, http.StatusRequestEntityTooLarge, "IMAGE_DISK_TOO_LARGE", "the image's disk is larger than a VM's root disk may be")
		return
	}
	if request.OSType == "" {
		request.OSType = "linux"
	}
	image, err := store.CreateUploadImage(r.Context(), projectID, domain.CreateUploadImageInput{
		Name: request.Name, OSType: request.OSType, Format: request.Format, FileName: request.FileName, VirtualSizeBytes: size})
	switch {
	case err == nil:
	case writeQuotaError(w, err):
		return
	case errors.Is(err, storepkg.ErrTooManyPendingUploads):
		writeError(w, http.StatusConflict, "IMAGE_UPLOADS_PENDING", "too many images of this project wait for their upload; finish or delete some first")
		return
	case errors.Is(err, storepkg.ErrImageNameTaken):
		writeError(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "an image with this name already exists")
		return
	case errors.Is(err, storepkg.ErrImageOSTypeInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_OS_TYPE_INVALID", "osType must be linux or windows")
		return
	case errors.Is(err, storepkg.ErrImageFormatInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_FORMAT_INVALID", "format must be disk or iso")
		return
	default:
		log.Printf("register upload %q: %v", request.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	deps.ImageUploads.Expect(image.ID, image.CreatedAt, header, request.FileBytes)
	writeJSON(w, http.StatusCreated, map[string]any{"data": image})
}

// receiveUpload streams a registered upload's file to CDI. list returns the images of the route's scope.
func receiveUpload(w http.ResponseWriter, r *http.Request, deps Dependencies, store Store, list func(context.Context) ([]domain.Image, error), scope string) {
	if deps.ImageUploader == nil || deps.ImageUploads == nil {
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_UNAVAILABLE", "image uploads need the cluster")
		return
	}
	imageID := chi.URLParam(r, "imageID")
	images, err := list(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "IMAGES_UNAVAILABLE", "failed to list images")
		return
	}
	var image *domain.Image
	for i := range images {
		if images[i].ID == imageID && images[i].Scope == scope {
			image = &images[i]
		}
	}
	if image == nil {
		writeError(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "image was not found")
		return
	}
	if image.Status != "Uploading" || image.SourceKind != domain.ImageSourceUpload {
		writeError(w, http.StatusConflict, "IMAGE_NOT_UPLOADING", "this image takes no upload; delete it and register it again")
		return
	}
	stream, stop := context.WithCancel(r.Context())
	defer stop()
	want, ok, busy := deps.ImageUploads.Begin(imageID, image.CreatedAt, stop)
	if busy {
		writeError(w, http.StatusConflict, "IMAGE_UPLOAD_BUSY", "this image is already being uploaded")
		return
	}
	// Recording the outcome must not depend on the browser staying connected.
	ctx := context.WithoutCancel(r.Context())
	fail := func(message string) {
		failed, err := store.FailImageUpload(ctx, imageID, image.CreatedAt, message)
		if err != nil {
			log.Printf("upload %s: record failure: %v", imageID, err)
		}
		if failed {
			// Otherwise the upload is no longer Uploading, as another stream finished it meanwhile, or its image is gone.
			deleteImageCache(ctx, deps.ImageCache, imageID)
		}
	}
	if !ok {
		// Registered before this process started: its header is gone and so is its stream.
		fail(uploadBroken)
		writeError(w, http.StatusConflict, "IMAGE_NOT_UPLOADING", "this upload was cut off; delete the image and register it again")
		return
	}
	defer deps.ImageUploads.End(imageID, want)

	if r.ContentLength >= 0 && r.ContentLength != want.size {
		fail(uploadMismatch)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_MISMATCH", "the file is not the one registered")
		return
	}
	head := make([]byte, len(want.header))
	if _, err := io.ReadFull(r.Body, head); err != nil {
		fail(uploadBroken)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_BROKEN", "the upload broke off")
		return
	}
	if !bytes.Equal(head, want.header) {
		fail(uploadMismatch)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_MISMATCH", "the file is not the one registered")
		return
	}
	if err := deps.ImageUploader.WaitUploadReady(stream, *image); err != nil {
		log.Printf("upload %s: %v", imageID, err)
		fail(uploadBroken)
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_FAILED", "the cluster did not get ready for the file")
		return
	}
	counter := &progressReader{reader: io.MultiReader(bytes.NewReader(head), r.Body), size: want.size, report: func(percent int) {
		if err := store.SetImageProgress(ctx, imageID, image.CreatedAt, &percent); err != nil {
			log.Printf("upload %s: progress: %v", imageID, err)
		}
	}}
	err = deps.ImageUploader.Send(stream, *image, counter, want.size)
	if refused := (*kubevirt.FileRefusedError)(nil); errors.As(err, &refused) {
		// The cluster got the file and could not make a disk of it: sending it again would not help.
		log.Printf("upload %s: refused after %d of %d bytes: %v", imageID, counter.sent, want.size, err)
		fail(refused.Words)
		writeError(w, http.StatusUnprocessableEntity, "IMAGE_FILE_REFUSED", "the cluster could not make a disk of the file")
		return
	}
	if err != nil || counter.sent != want.size {
		log.Printf("upload %s: sent %d of %d bytes: %v", imageID, counter.sent, want.size, err)
		fail(uploadBroken)
		writeError(w, http.StatusBadGateway, "IMAGE_UPLOAD_FAILED", "the upload broke off")
		return
	}
	if _, err := store.FinishImageUpload(ctx, imageID, image.CreatedAt); err != nil {
		log.Printf("upload %s: record finish: %v", imageID, err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// progressReader counts what passes through it and reports the share sent, at most every progressEvery.
// It stays below 100 until the cluster has the whole file. The HTTP transport reads it in a goroutine of its own.
type progressReader struct {
	reader   io.Reader
	size     int64
	sent     int64
	reported time.Time
	report   func(percent int)
}

func (p *progressReader) Read(b []byte) (n int, err error) {
	defer crash.Into(&err, "read an upload")
	n, err = p.reader.Read(b)
	p.sent += int64(n)
	if n > 0 && time.Since(p.reported) >= progressEvery {
		p.reported = time.Now()
		p.report(int(min(p.sent*100/p.size, 99)))
	}
	return n, err
}

// largestRootDiskBytes is the largest root disk a VM may get: that of the largest machine type users may pick,
// or the custom size limit when custom sizes are on.
func largestRootDiskBytes(ctx context.Context, store Store) (int64, error) {
	types, err := store.ListMachineTypes(ctx)
	if err != nil {
		return 0, err
	}
	var largest int64
	for _, machineType := range types {
		largest = max(largest, machineType.RootDiskBytes)
	}
	custom, err := store.GetCustomMachineTypeSettings(ctx)
	if err != nil {
		return 0, err
	}
	if custom.Enabled {
		largest = max(largest, custom.MaxRootDiskBytes)
	}
	return largest, nil
}
