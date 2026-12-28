package kubevirt

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
)

// kamajiRenewsBefore is certificate-expiration-deadline in deploy/dev/kamaji/values.yaml. Kamaji does not leave a
// cluster's CA to its end: that long before it, it makes a new one unasked, and all workers drop off.
const kamajiRenewsBefore = 720 * time.Hour

// CertificatesDue says by when the first of a cluster's certificates that nobody renews has to be renewed: those of its
// etcd and its CA. It fails with ErrNoKubeconfig for a cluster that is still being made.
func (c *ControlPlanes) CertificatesDue(ctx context.Context, id string) (time.Time, error) {
	none := time.Time{}
	kubeconfig, err := c.kubeconfig(ctx, id, "super-admin.svc")
	if err != nil {
		return none, err
	}
	config, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return none, errors.New("the kubeconfig cannot be read") // the error could hold a part of it
	}
	first, err := certificatesEnd(config.CAData)
	if err != nil {
		return none, fmt.Errorf("the cluster's ca: %w", err)
	}
	first = first.Add(-kamajiRenewsBefore)
	secret, err := c.client.Resource(secrets).Namespace(c.namespace).Get(ctx, etcdName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		plane, err := c.resources().Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			return none, fmt.Errorf("read control plane: %w", err)
		}
		if store, _, _ := unstructured.NestedString(plane.Object, "spec", "dataStore"); store == id {
			return none, errors.New("etcd's certificate is gone")
		}
		return first, nil // it is in the shared etcd
	}
	if err != nil {
		return none, fmt.Errorf("read etcd's certificate: %w", err)
	}
	for _, name := range []string{"ca.crt", "tls.crt"} {
		value, _, _ := unstructured.NestedString(secret.Object, "data", name)
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return none, fmt.Errorf("etcd's %s cannot be decoded", name)
		}
		end, err := certificatesEnd(data)
		if err != nil {
			return none, fmt.Errorf("etcd's %s: %w", name, err)
		}
		if end.Before(first) {
			first = end
		}
	}
	return first, nil
}

// certificatesEnd is when the first of some certificates ends.
func certificatesEnd(data []byte) (first time.Time, err error) {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			break
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return time.Time{}, err
		}
		if first.IsZero() || certificate.NotAfter.Before(first) {
			first = certificate.NotAfter
		}
	}
	if first.IsZero() {
		return first, errors.New("there is no certificate")
	}
	return first, nil
}
