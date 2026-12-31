package kubevirt

import (
	"bytes"
	"context"
	"errors"
	"log"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func storageClassObject(name, driver string, parameters map[string]any, options ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": map[string]any{"name": name},
		"provisioner": driver, "parameters": parameters, "mountOptions": options,
	}}
}

// storagesOf has VMs' disks in fast and Fjord Cloud's own volume in slow.
func storagesOf(t *testing.T, objects ...runtime.Object) (*Storages, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), append(objects, claim("db", "slow"))...)
	storages, err := NewStorages(NewStatusReader("fjord-vms", "fast", client), "fjord-vms/db")
	if err != nil {
		t.Fatal(err)
	}
	return storages, client
}

func TestNewStorages(t *testing.T) {
	status := NewStatusReader("fjord-vms", "fast", nil)
	for _, wrong := range []string{"backup", "/backup", "fjord-system/", "a/b/c", "a/b,c"} {
		if _, err := NewStorages(status, wrong); err == nil {
			t.Errorf("%q is taken", wrong)
		}
	}
	if s, err := NewStorages(status, " a/b, c/d,"); err != nil || len(s.claims) != 2 || s.claims[1] != (claimKey{"c", "d"}) {
		t.Errorf("%+v %v", s, err)
	}
}

func TestStorages(t *testing.T) {
	parameters := map[string]any{"server": "nfs.example.com", "share": "/export"}
	// Another driver's parameters may be anything, also what is secret. A class that nothing of ours is in is not shown.
	storages, client := storagesOf(t, storageClassObject("fast", nfsDriver, parameters), storageClassObject("slow", "block.example.com", parameters), storageClassObject("unused", nfsDriver, parameters))
	want := []domain.Storage{
		{Name: "fast", Kind: domain.StorageNFS, VMDisks: true, Driver: nfsDriver, Server: "nfs.example.com", Path: "/export"},
		{Name: "slow", Kind: domain.StorageOther, System: true, Driver: "block.example.com"},
	}
	if got, err := storages.Storages(context.Background()); err != nil || !slices.Equal(got, want) {
		t.Errorf("%+v %v", got, err)
	}
	// When the cluster does not say any more, they are as they were.
	away := true
	client.PrependReactor("get", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return away, nil, errors.New("away")
	})
	if got, err := storages.Storages(context.Background()); err == nil || !slices.Equal(got, want) {
		t.Errorf("without the cluster: %+v %v", got, err)
	}
	// When it never did, that of VMs' disks is there all the same, and so is that of the own volume, whose name is not known.
	storages, _ = storagesOf(t)
	storages.client = client
	if got, err := storages.Storages(context.Background()); err == nil || !slices.Equal(got, []domain.Storage{{Name: "fast", Kind: domain.StorageUnread, VMDisks: true},
		{Kind: domain.StorageUnread, System: true, Claim: "fjord-vms/db"}}) {
		t.Errorf("never read: %+v %v", got, err)
	}
	if answered, _ := storages.Answers(context.Background()); len(answered) != 0 {
		t.Errorf("one that was never read answers: %v", answered)
	}
	// Once it was read it is no longer apart.
	away = false
	if got, _ := storages.Storages(context.Background()); len(got) != 2 || got[1].Name != "slow" || got[1].Claim != "" {
		t.Errorf("read at last: %+v", got)
	}
	// A claim that is not there, as one misspelled, is not passed over either.
	storages.claims = append(storages.claims, claimKey{"fjord-vms", "bd"})
	if got, err := storages.Storages(context.Background()); err == nil || len(got) != 3 || got[2].Claim != "fjord-vms/bd" || got[2].Name != "" {
		t.Errorf("no such claim: %+v %v", got, err)
	}
	// One storage for all is one, and both things.
	away = false
	storages, _ = storagesOf(t, storageClassObject("fast", nfsDriver, parameters))
	storages.vmClass = "slow"
	if got, _ := storages.Storages(context.Background()); len(got) != 1 || !got[0].VMDisks || !got[0].System {
		t.Errorf("one for all: %+v", got)
	}
}

// A claim without a storage class is read well and tells of no storage: only the log can say why it stays unknown, and once.
func TestAClaimWithoutAClassIsLoggedOnce(t *testing.T) {
	var written bytes.Buffer
	log.SetOutput(&written)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	storages, client := storagesOf(t, claim("bare", ""), storageClassObject("fast", nfsDriver, nil), storageClassObject("slow", nfsDriver, nil))
	storages.claims = append(storages.claims, claimKey{"fjord-vms", "bare"})
	for range 3 {
		if got, err := storages.Storages(context.Background()); err != nil || len(got) != 3 || got[2].Claim != "fjord-vms/bare" {
			t.Fatalf("%+v %v", got, err)
		}
	}
	if said := strings.Count(written.String(), "volume claim fjord-vms/bare has no storage class"); said != 1 || strings.Count(written.String(), "\n") != 1 {
		t.Errorf("said %d times: %q", said, written.String())
	}
	// Made anew with a class it is known, and once more without one it is news again.
	bare := func(class string) {
		if err := client.Tracker().Update(pvcGVR, claim("bare", class), "fjord-vms"); err != nil {
			t.Fatal(err)
		}
		if _, err := storages.Storages(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	bare("slow")
	bare("")
	if said := strings.Count(written.String(), "has no storage class"); said != 2 {
		t.Errorf("said %d times in all", said)
	}
}

func TestStorageAnswers(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	ask := func(driver, server string, options ...any) (map[string]bool, map[string]error) {
		storages, _ := storagesOf(t, storageClassObject("fast", nfsDriver, map[string]any{"server": "127.0.0.1"}, "nfsvers=4.1", "hard,port="+port),
			storageClassObject("slow", driver, map[string]any{"server": server}, options...))
		return storages.Answers(context.Background())
	}
	if got, unread := ask(nfsDriver, "127.0.0.1", "port=1"); len(unread) != 0 || !maps.Equal(got, map[string]bool{"fast": true, "slow": false}) {
		t.Errorf("one of two: %v %v", got, unread)
	}
	for _, server := range []string{"127.0.0.1", ""} {
		driver := map[bool]string{true: nfsDriver, false: "block.example.com"}[server == ""]
		if got, unread := ask(driver, server); len(unread) != 0 || !maps.Equal(got, map[string]bool{"fast": true}) {
			t.Errorf("one that cannot be asked (%s): %v %v", driver, got, unread)
		}
	}
	// Not to know the name is not the server's silence, and the log does not get the name.
	if got, unread := ask(nfsDriver, "nfs.invalid"); !maps.Equal(got, map[string]bool{"fast": true}) || unread["slow"] == nil || strings.Contains(unread["slow"].Error(), "nfs.invalid") {
		t.Errorf("an unknown name: %v %v", got, unread)
	}
	_ = listener.Close()
	if got, unread := ask(nfsDriver, ""); len(unread) != 0 || !maps.Equal(got, map[string]bool{"fast": false}) {
		t.Errorf("one that is gone: %v %v", got, unread)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if got, err := answers(ended, "127.0.0.1:"+port); err == nil || got {
		t.Errorf("without time to answer: %v %v", got, err)
	}
}
