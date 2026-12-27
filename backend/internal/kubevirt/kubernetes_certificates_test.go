package kubevirt

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestCertificatesDue(t *testing.T) {
	c := testControlPlanes()
	if _, err := c.CertificatesDue(t.Context(), "k8s-1"); !errors.Is(err, ErrNoKubeconfig) {
		t.Fatalf("while it is made: %v", err)
	}
	// Certificates that are made at a time end etcdCertificateLife after it.
	made := time.Now().Truncate(time.Second).UTC()
	certificates := func(at time.Time) map[string]any {
		data, err := newEtcdCertificates("etcd", at)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	put := func(name string, data map[string]any) {
		t.Helper()
		of := c.client.Resource(secrets).Namespace(c.namespace)
		_ = of.Delete(t.Context(), name, metav1.DeleteOptions{})
		if _, err := of.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "namespace": c.namespace}, "data": data,
		}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ca := func(at time.Time) {
		t.Helper()
		put("k8s-1-admin-kubeconfig", map[string]any{"super-admin.svc": base64.StdEncoding.EncodeToString(fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters: [{name: a, cluster: {server: "https://a", certificate-authority-data: %s}}]
users: [{name: a, user: {token: t}}]
contexts: [{name: a, context: {cluster: a, user: a}}]
current-context: a
`, certificates(at)["ca.crt"]))})
	}
	ends := func(what string, at time.Time) {
		t.Helper()
		if got, err := c.CertificatesDue(t.Context(), "k8s-1"); err != nil || !got.Equal(at.Add(etcdCertificateLife)) {
			t.Errorf("%s: %s, %v; want %s", what, got, err, at.Add(etcdCertificateLife))
		}
	}
	plane := func(store string) {
		t.Helper()
		_ = c.resources().Delete(t.Context(), "k8s-1", metav1.DeleteOptions{})
		if _, err := c.resources().Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kamaji.clastix.io/v1alpha1", "kind": "TenantControlPlane",
			"metadata": map[string]any{"name": "k8s-1", "namespace": c.namespace}, "spec": map[string]any{"dataStore": store},
		}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ca(made)
	plane("default")
	ends("in the shared etcd, the ca before Kamaji makes a new one", made.Add(-kamajiRenewsBefore))
	plane("k8s-1")
	if due, err := c.CertificatesDue(t.Context(), "k8s-1"); err == nil {
		t.Errorf("without the certificate of its own etcd: %s", due)
	}
	if _, err := c.applyStorage(t.Context(), domain.KubernetesControlPlane{ID: "k8s-1", ProjectID: "platform"}); err != nil {
		t.Fatal(err)
	}
	ends("its own etcd is younger", made.Add(-kamajiRenewsBefore))
	ca(made.Add(2 * kamajiRenewsBefore)) // from here on etcd's are first

	later, sooner := certificates(made.Add(time.Hour)), certificates(made.Add(-time.Hour))
	put(etcdName("k8s-1"), map[string]any{"ca.crt": sooner["ca.crt"], "tls.crt": later["tls.crt"]})
	ends("etcd's CA", made.Add(-time.Hour))
	put(etcdName("k8s-1"), map[string]any{"ca.crt": later["ca.crt"], "tls.crt": sooner["tls.crt"]})
	ends("etcd's certificate", made.Add(-time.Hour))
	both := append(decode(later["ca.crt"]), decode(sooner["ca.crt"])...)
	put(etcdName("k8s-1"), map[string]any{"ca.crt": base64.StdEncoding.EncodeToString(both), "tls.crt": later["tls.crt"]})
	ends("the second of two CAs", made.Add(-time.Hour))

	for what, value := range map[string]any{"none": "", "no certificate": base64.StdEncoding.EncodeToString([]byte("x")), "not decodable": "%"} {
		put(etcdName("k8s-1"), map[string]any{"ca.crt": later["ca.crt"], "tls.crt": value})
		if end, err := c.CertificatesDue(t.Context(), "k8s-1"); err == nil {
			t.Errorf("%s: %s", what, end)
		}
	}
}

func TestKamajiRenewsWhenWeSay(t *testing.T) {
	values, err := os.ReadFile("../../../deploy/dev/kamaji/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("--certificate-expiration-deadline=%dh\n", kamajiRenewsBefore/time.Hour); !strings.Contains(string(values), want) {
		t.Errorf("no %q in the values", want)
	}
}
