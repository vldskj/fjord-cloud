package kubevirt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

var alpineUpload = domain.Image{ID: "platform-alpine", CacheVolume: "image-platform-alpine", SourceKind: domain.ImageSourceUpload,
	CreatedAt: time.Unix(1700000000, 1000)}

// uploadVolume is the DataVolume the image cache makes for an image.
func uploadVolume(image domain.Image, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": image.CacheVolume, "namespace": "fjord-vms",
			"annotations": map[string]any{"fjord-cloud.io/source-url": imageSourceKey(image)}},
		"status": map[string]any{"phase": phase},
	}}
}

func uploadProxyCA(server *httptest.Server) *unstructured.Unstructured {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cdi-uploadproxy-signer-bundle", "namespace": "cdi"},
		"data":     map[string]any{"ca-bundle.crt": string(ca)},
	}}
}

func uploadClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "upload.cdi.kubevirt.io", Version: "v1beta1", Resource: "uploadtokenrequests"}: "UploadTokenRequestList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:                "DataVolumeList",
			{Version: "v1", Resource: "configmaps"}:                                                "ConfigMapList",
		}, objects...)
	client.PrependReactor("create", "uploadtokenrequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if pvc, _, _ := unstructured.NestedString(request.Object, "spec", "pvcName"); pvc != "image-platform-alpine" {
			return true, nil, io.ErrUnexpectedEOF
		}
		_ = unstructured.SetNestedField(request.Object, "tok-123", "status", "token")
		return true, request, nil
	})
	return client
}

func TestUploaderSendsWithToken(t *testing.T) {
	var gotAuth, gotBody, gotType string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta1/upload" || r.Method != http.MethodPost {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		gotAuth, gotType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
	}))
	defer server.Close()
	uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server), uploadVolume(alpineUpload, "UploadReady")), server.URL)
	if err := uploader.Send(context.Background(), alpineUpload, strings.NewReader("disk bytes"), 10); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok-123" || gotBody != "disk bytes" || gotType != "application/octet-stream" {
		t.Fatalf("auth %q, type %q, body %q", gotAuth, gotType, gotBody)
	}
}

func TestUploaderRefusesAnUnknownCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another-ca"}, IsCA: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := uploadProxyCA(server)
	ca.Object["data"] = map[string]any{"ca-bundle.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	uploader := NewUploader("fjord-vms", uploadClient(ca, uploadVolume(alpineUpload, "UploadReady")), server.URL)
	if err := uploader.Send(context.Background(), alpineUpload, strings.NewReader("x"), 1); err == nil {
		t.Fatal("sent to a proxy whose certificate CDI did not sign")
	}
}

func TestUploaderReportsAProxyError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "no space left", http.StatusInternalServerError)
	}))
	defer server.Close()
	uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server), uploadVolume(alpineUpload, "UploadReady")), server.URL)
	err := uploader.Send(context.Background(), alpineUpload, strings.NewReader("x"), 1)
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("err %v", err)
	}
}

func TestWaitUploadReady(t *testing.T) {
	dv := func(phase string) *unstructured.Unstructured { return uploadVolume(alpineUpload, phase) }
	ready := NewUploader("fjord-vms", uploadClient(dv("UploadReady")), "https://proxy")
	if err := ready.WaitUploadReady(context.Background(), alpineUpload); err != nil {
		t.Fatal(err)
	}
	waiting := NewUploader("fjord-vms", uploadClient(dv("UploadScheduled")), "https://proxy")
	waiting.readyTimeout, waiting.pollInterval = 50*time.Millisecond, 10*time.Millisecond
	if err := waiting.WaitUploadReady(context.Background(), alpineUpload); err == nil {
		t.Fatal("ready while CDI still schedules the upload server")
	}
}

// A file goes only into the volume made for its image, not into one of another image registered under the same name.
func TestUploaderLeavesAnotherImagesVolume(t *testing.T) {
	asked := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer server.Close()
	later := alpineUpload
	later.CreatedAt = later.CreatedAt.Add(time.Second)
	uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server), uploadVolume(later, "UploadReady")), server.URL)
	uploader.readyTimeout, uploader.pollInterval = 50*time.Millisecond, 10*time.Millisecond
	if err := uploader.WaitUploadReady(context.Background(), alpineUpload); err == nil {
		t.Error("ready though the volume is another image's")
	}
	if err := uploader.Send(context.Background(), alpineUpload, strings.NewReader("x"), 1); err == nil || asked {
		t.Errorf("sent: %v, %v", asked, err)
	}
	if err := uploader.Send(context.Background(), later, strings.NewReader("x"), 1); err != nil || !asked {
		t.Errorf("its own: %v, %v", asked, err)
	}
}

// When CDI's upload server cannot make a disk of the file it got whole, it says so in words of its own (CDI v1.67.0
// pkg/uploadserver/uploadserver.go handleStreamError); a file that broke off on its way is no such answer.
func TestUploaderTellsAFileTheClusterRefused(t *testing.T) {
	for _, tc := range []struct {
		code    int
		answer  string
		refused bool
	}{
		{http.StatusInternalServerError, "Saving stream failed: Unable to convert source data to target format: Conversion to Raw failed", true},
		{http.StatusBadRequest, "Saving stream failed: effective image size is larger than the reported available storage: x", true},
		{http.StatusInternalServerError, "no space left", false},
		{http.StatusBadGateway, "", false},
	} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.answer)
		}))
		uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server), uploadVolume(alpineUpload, "UploadReady")), server.URL)
		err := uploader.Send(context.Background(), alpineUpload, strings.NewReader("x"), 1)
		server.Close()
		var refused *FileRefusedError
		if errors.As(err, &refused) != tc.refused || err == nil {
			t.Errorf("%d %q: %v, refused %v", tc.code, tc.answer, err, tc.refused)
		}
		if tc.refused && refused.Words != tc.answer {
			t.Errorf("words %q, want %q", refused.Words, tc.answer)
		}
	}
}
