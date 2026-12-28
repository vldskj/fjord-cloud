package kubevirt

import (
	"context"
	"net"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func storageClassObject(driver string, parameters map[string]any, options ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": map[string]any{"name": "fast"},
		"provisioner": driver, "parameters": parameters, "mountOptions": options,
	}}
}

func storageReader(class *unstructured.Unstructured) *StatusReader {
	return NewStatusReader("fjord-vms", "fast", dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), class))
}

func TestStorageClass(t *testing.T) {
	nfs := map[string]any{"server": "nfs.example.com", "share": "/export"}
	got, err := storageReader(storageClassObject(nfsDriver, nfs)).StorageClass(context.Background())
	if want := (domain.StorageClass{Name: "fast", Kind: domain.StorageNFS, Driver: nfsDriver, Server: "nfs.example.com", Path: "/export"}); err != nil || got != want {
		t.Errorf("%+v %v", got, err)
	}
	// Another driver's parameters may be anything, also what is secret.
	got, err = storageReader(storageClassObject("block.example.com", nfs)).StorageClass(context.Background())
	if want := (domain.StorageClass{Name: "fast", Kind: domain.StorageOther, Driver: "block.example.com"}); err != nil || got != want {
		t.Errorf("%+v %v", got, err)
	}
}

func TestStorageAnswers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	ask := func(driver, server string, options ...any) (*bool, error) {
		return storageReader(storageClassObject(driver, map[string]any{"server": server}, options...)).StorageAnswers(context.Background())
	}
	if got, err := ask(nfsDriver, "127.0.0.1", "nfsvers=4.1", "hard,port="+port); err != nil || got == nil || !*got {
		t.Errorf("one that listens: %v %v", got, err)
	}
	_ = listener.Close()
	if got, err := ask(nfsDriver, "127.0.0.1", "port="+port); err != nil || got == nil || *got {
		t.Errorf("one that does not: %v %v", got, err)
	}
	if got, err := ask("block.example.com", "127.0.0.1", "port="+port); err != nil || got != nil {
		t.Errorf("another driver: %v %v", got, err)
	}
	if got, err := ask(nfsDriver, ""); err != nil || got != nil {
		t.Errorf("no server: %v %v", got, err)
	}
	// Not to know the name is not the server's silence, and the log does not get the name.
	if got, err := ask(nfsDriver, "nfs.invalid"); err == nil || got != nil || strings.Contains(err.Error(), "nfs.invalid") {
		t.Errorf("an unknown name: %v %v", got, err)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if got, err := answers(ended, "127.0.0.1:"+port); err == nil || got != nil {
		t.Errorf("without time to answer: %v %v", got, err)
	}
}
