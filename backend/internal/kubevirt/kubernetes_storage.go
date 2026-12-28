package kubevirt

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// Every user cluster has an etcd of its own, so that one that fills it up stops only itself. etcd's limit is for the
// whole database: in a shared one nothing keeps a cluster from using it all.

const (
	etcdPort        = 2379
	etcdMetricsPort = 2381
	// etcdQuota is what a cluster can store. The API server keeps most of it in memory and needs as much again to list
	// it, so more would take that server down when users look for what to delete. The memory limits here and in
	// kamaji.go were measured with it: change them together. The volume is larger, as etcd must stop before the disk
	// is full.
	etcdQuota  = int64(128) << 20
	etcdVolume = "2Gi"
	// etcdCertificateLife is long because nothing renews these certificates.
	etcdCertificateLife = 10 * 365 * 24 * time.Hour
)

var (
	dataStores   = schema.GroupVersionResource{Group: "kamaji.clastix.io", Version: "v1alpha1", Resource: "datastores"}
	statefulSets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	k8sServices  = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	k8sClaims    = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
)

const (
	// etcdStartTimeout is when an etcd that is still not up counts as a failure.
	etcdStartTimeout = 10 * time.Minute
	// etcdDeleteTimeout is how long Kamaji may clean up in the etcd of a deleted cluster.
	etcdDeleteTimeout = 3 * time.Minute
)

// ErrControlPlaneStorageStarting is returned by Apply while a new control plane waits for its etcd.
var ErrControlPlaneStorageStarting = errors.New("the storage of the control plane is starting")

func etcdName(id string) string { return id + "-etcd" }

func (c *ControlPlanes) etcdHost(id string) string {
	return etcdName(id) + "." + c.namespace + ".svc"
}

// applyStorage makes the etcd of a new control plane and says whether it is up. The
// certificates and the address belong to the StatefulSet and go with it.
func (c *ControlPlanes) applyStorage(ctx context.Context, cp domain.KubernetesControlPlane) (bool, error) {
	set, err := c.ensure(ctx, statefulSets, c.namespace, etcdName(cp.ID), func() (map[string]any, error) {
		return c.buildEtcd(cp), nil
	})
	if err != nil {
		return false, err
	}
	if set.GetDeletionTimestamp() != nil {
		return false, fmt.Errorf("etcd of %s is still being deleted", cp.ID)
	}
	owned := func(kind, version string) map[string]any {
		return map[string]any{
			"apiVersion": version, "kind": kind,
			"metadata": map[string]any{
				"name": etcdName(cp.ID), "namespace": c.namespace, "labels": etcdLabels(cp),
				"ownerReferences": []any{map[string]any{
					"apiVersion": "apps/v1", "kind": "StatefulSet", "name": set.GetName(), "uid": string(set.GetUID()),
				}},
			},
		}
	}
	if _, err := c.ensure(ctx, secrets, c.namespace, etcdName(cp.ID), func() (map[string]any, error) {
		data, err := newEtcdCertificates(c.etcdHost(cp.ID), time.Now())
		if err != nil {
			return nil, err
		}
		secret := owned("Secret", "v1")
		secret["type"], secret["data"] = "Opaque", data
		return secret, nil
	}); err != nil {
		return false, err
	}
	if _, err := c.ensure(ctx, k8sServices, c.namespace, etcdName(cp.ID), func() (map[string]any, error) {
		service := owned("Service", "v1")
		service["spec"] = map[string]any{
			"selector": etcdSelector(cp.ID),
			"ports":    []any{map[string]any{"name": "client", "port": int64(etcdPort), "targetPort": int64(etcdPort), "protocol": "TCP"}},
		}
		return service, nil
	}); err != nil {
		return false, err
	}
	if _, err := c.ensure(ctx, dataStores, "", cp.ID, func() (map[string]any, error) { return c.buildDataStore(cp), nil }); err != nil {
		return false, err
	}
	if _, err := c.ensure(ctx, k8sClaims, c.namespace, etcdBackupName(cp.ID), func() (map[string]any, error) { return c.buildEtcdBackupClaim(cp), nil }); err != nil {
		return false, err
	}
	if _, err := c.ensure(ctx, cronJobs, c.namespace, etcdBackupName(cp.ID), func() (map[string]any, error) { return c.buildEtcdBackup(cp), nil }); err != nil {
		return false, err
	}
	ready, _, _ := unstructured.NestedInt64(set.Object, "status", "readyReplicas")
	if ready > 0 {
		return true, nil
	}
	if made := set.GetCreationTimestamp(); !made.IsZero() && time.Since(made.Time) > etcdStartTimeout {
		return false, fmt.Errorf("etcd is not up after %s", time.Since(made.Time).Round(time.Second))
	}
	return false, nil
}

// ensure returns an object, and makes it when it is not there. It never changes one.
func (c *ControlPlanes) ensure(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string, build func() (map[string]any, error)) (*unstructured.Unstructured, error) {
	resources := c.client.Resource(gvr).Namespace(namespace)
	object, err := resources.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return object, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read %s %s: %w", gvr.Resource, name, err)
	}
	content, err := build()
	if err != nil {
		return nil, fmt.Errorf("build %s %s: %w", gvr.Resource, name, err)
	}
	if object, err = resources.Create(ctx, &unstructured.Unstructured{Object: content}, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create %s %s: %w", gvr.Resource, name, err)
	}
	return object, nil
}

// deleteStorage takes away the etcd of a control plane that has gone, with its data, and says whether nothing of it
// is left. A cluster in the shared etcd has none.
func (c *ControlPlanes) deleteStorage(ctx context.Context, id string) (bool, error) {
	return c.deleteStorageObjects(ctx, id, true)
}

// deleteStorageObjects leaves what Kamaji knows it by and the backups when it is not to delete all.
func (c *ControlPlanes) deleteStorageObjects(ctx context.Context, id string, all bool) (bool, error) {
	gone := true
	background := metav1.DeletePropagationBackground
	for _, o := range []struct {
		gvr       schema.GroupVersionResource
		namespace string
		name      string
		delete    bool
		last      bool
	}{
		{dataStores, "", id, true, true},
		{cronJobs, c.namespace, etcdBackupName(id), true, true},
		{k8sClaims, c.namespace, etcdBackupName(id), true, true},
		{statefulSets, c.namespace, etcdName(id), true, false},
		// It goes with the StatefulSet too, but not when that was deleted before Kubernetes made it the owner.
		{k8sClaims, c.namespace, "data-" + etcdName(id) + "-0", true, false},
		// These go by themselves.
		{secrets, c.namespace, etcdName(id), false, false},
		{k8sServices, c.namespace, etcdName(id), false, false},
	} {
		if o.last && !all {
			continue
		}
		resources := c.client.Resource(o.gvr).Namespace(o.namespace)
		_, err := resources.Get(ctx, o.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read %s %s: %w", o.gvr.Resource, o.name, err)
		}
		gone = false
		if !o.delete {
			continue
		}
		if err := resources.Delete(ctx, o.name, metav1.DeleteOptions{PropagationPolicy: &background}); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete %s %s: %w", o.gvr.Resource, o.name, err)
		}
	}
	return gone, nil
}

// replaceDeadStorage puts an empty etcd in the place of one in which Kamaji does not get done with its cleaning up, such
// as one that cannot start any more. Kamaji keeps a deleted control plane until it is, and what is in there goes
// anyway. It takes several calls.
func (c *ControlPlanes) replaceDeadStorage(ctx context.Context, id string) error {
	plane, err := c.resources().Get(ctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read control plane: %w", err)
	}
	deleted := plane.GetDeletionTimestamp()
	store, _, _ := unstructured.NestedString(plane.Object, "spec", "dataStore")
	if deleted == nil || time.Since(deleted.Time) < etcdDeleteTimeout || store != id {
		return nil
	}
	set, err := c.client.Resource(statefulSets).Namespace(c.namespace).Get(ctx, etcdName(id), metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("read etcd: %w", err)
	}
	if err != nil || !set.GetCreationTimestamp().After(deleted.Time) {
		if gone, err := c.deleteStorageObjects(ctx, id, false); err != nil || !gone {
			return err
		}
	}
	// Also when the empty one is there: making the rest of it may have failed.
	_, err = c.applyStorage(ctx, domain.KubernetesControlPlane{ID: id, ProjectID: plane.GetLabels()["fjord-cloud.io/project"]})
	return err
}

func etcdSelector(id string) map[string]any {
	return map[string]any{"app.kubernetes.io/component": "kubernetes-etcd", kubernetesClusterIDLabel: id}
}

func etcdLabels(cp domain.KubernetesControlPlane) map[string]any {
	labels := etcdSelector(cp.ID)
	labels["app.kubernetes.io/managed-by"] = "fjord"
	labels["fjord-cloud.io/project"] = cp.ProjectID
	return labels
}

// buildEtcd builds a single member. Its peer port is for itself only.
func (c *ControlPlanes) buildEtcd(cp domain.KubernetesControlPlane) map[string]any {
	probe := func(path string, period, failures int64) map[string]any {
		return map[string]any{
			"httpGet":       map[string]any{"path": path, "port": int64(etcdMetricsPort)},
			"periodSeconds": period, "timeoutSeconds": int64(10), "failureThreshold": failures,
		}
	}
	claim := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": etcdVolume}},
	}
	if c.storageClass != "" {
		claim["storageClassName"] = c.storageClass
	}
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"name": etcdName(cp.ID), "namespace": c.namespace, "labels": etcdLabels(cp)},
		"spec": map[string]any{
			"replicas":    int64(1),
			"serviceName": etcdName(cp.ID),
			"selector":    map[string]any{"matchLabels": etcdSelector(cp.ID)},
			// The data goes with the cluster.
			"persistentVolumeClaimRetentionPolicy": map[string]any{"whenDeleted": "Delete", "whenScaled": "Retain"},
			"volumeClaimTemplates": []any{map[string]any{
				"metadata": map[string]any{"name": "data"}, "spec": claim,
			}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": etcdLabels(cp)},
				"spec": map[string]any{
					"automountServiceAccountToken": false,
					"topologySpreadConstraints":    []any{spreadOverNodes("kubernetes-etcd")},
					"containers": []any{map[string]any{
						"name":            "etcd",
						"image":           c.etcdImage,
						"imagePullPolicy": "IfNotPresent",
						"command": []any{
							"etcd", "--name=etcd", "--data-dir=/var/run/etcd/data",
							"--listen-client-urls=https://0.0.0.0:" + strconv.Itoa(etcdPort),
							"--advertise-client-urls=https://" + c.etcdHost(cp.ID) + ":" + strconv.Itoa(etcdPort),
							"--listen-peer-urls=http://127.0.0.1:2380",
							"--initial-advertise-peer-urls=http://127.0.0.1:2380",
							"--initial-cluster=etcd=http://127.0.0.1:2380",
							"--listen-metrics-urls=http://0.0.0.0:" + strconv.Itoa(etcdMetricsPort),
							// Only who has a certificate of this cluster's CA gets in, so etcd's own users are not
							// turned on.
							"--client-cert-auth=true", "--trusted-ca-file=/pki/ca.crt",
							"--cert-file=/pki/tls.crt", "--key-file=/pki/tls.key",
							// The API server compacts too, but not while etcd is full.
							"--auto-compaction-mode=periodic", "--auto-compaction-retention=5m",
							"--quota-backend-bytes=" + strconv.FormatInt(etcdQuota, 10),
							// etcd keeps the last changes in memory for members that fell behind, 5000 or more unless told
							// otherwise. There are none, and with big values that took more memory than it has.
							"--snapshot-count=100", "--snapshot-catchup-entries=20",
						},
						"startupProbe":   probe("/readyz", 2, 150),
						"readinessProbe": probe("/readyz", 5, 3),
						"livenessProbe":  probe("/livez", 10, 30), // it does not answer while it is defragmented
						"securityContext": map[string]any{
							"allowPrivilegeEscalation": false,
							"readOnlyRootFilesystem":   true,
							"capabilities":             map[string]any{"drop": []any{"ALL"}},
						},
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "50m", "memory": "96Mi"},
							// The most seen with full storage was 439 MB, while 356,000 tiny objects were listed.
							"limits": map[string]any{"memory": "768Mi"},
						},
						"volumeMounts": []any{
							map[string]any{"name": "data", "mountPath": "/var/run/etcd"},
							map[string]any{"name": "pki", "mountPath": "/pki", "readOnly": true},
						},
					}},
					"volumes": []any{etcdCertificateVolume(cp.ID)},
				},
			},
		},
	}
}

func etcdCertificateVolume(id string) map[string]any {
	return map[string]any{"name": "pki", "secret": map[string]any{
		"secretName": etcdName(id),
		"items": []any{ // not the CA's key
			map[string]any{"key": "ca.crt", "path": "ca.crt"},
			map[string]any{"key": "tls.crt", "path": "tls.crt"},
			map[string]any{"key": "tls.key", "path": "tls.key"},
		},
	}}
}

// spreadOverNodes keeps the pods of all clusters that do the same from ending up on one node, as far as there are others
// with room.
func spreadOverNodes(component string) map[string]any {
	return map[string]any{
		"maxSkew": int64(1), "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "ScheduleAnyway",
		"labelSelector": map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/component": component}},
	}
}

func (c *ControlPlanes) buildDataStore(cp domain.KubernetesControlPlane) map[string]any {
	key := func(path string) map[string]any {
		return map[string]any{"secretReference": map[string]any{"name": etcdName(cp.ID), "namespace": c.namespace, "keyPath": path}}
	}
	return map[string]any{
		"apiVersion": dataStores.Group + "/" + dataStores.Version, "kind": "DataStore",
		"metadata": map[string]any{"name": cp.ID, "labels": etcdLabels(cp)},
		"spec": map[string]any{
			"driver":    "etcd",
			"exclusive": true,
			"endpoints": []any{c.etcdHost(cp.ID) + ":" + strconv.Itoa(etcdPort)},
			"tlsConfig": map[string]any{
				// Kamaji signs the API server's certificate with the CA.
				"certificateAuthority": map[string]any{"certificate": key("ca.crt"), "privateKey": key("ca.key")},
				"clientCertificate":    map[string]any{"certificate": key("tls.crt"), "privateKey": key("tls.key")},
			},
		},
	}
}

// newEtcdCertificates makes a CA and one certificate that etcd, Kamaji and Fjord use, as data of a secret.
func newEtcdCertificates(host string, now time.Time) (map[string]any, error) {
	data := map[string]any{}
	var ca *x509.Certificate
	var caKey *ecdsa.PrivateKey
	for _, name := range []string{"ca", "tls"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		if err != nil {
			return nil, err
		}
		certificate := &x509.Certificate{
			SerialNumber: serial, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(etcdCertificateLife), BasicConstraintsValid: true,
		}
		if name == "ca" {
			certificate.Subject = pkix.Name{CommonName: "etcd-ca"}
			certificate.IsCA, certificate.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
			ca, caKey = certificate, key
		} else {
			certificate.Subject = pkix.Name{CommonName: "root"}
			certificate.DNSNames = []string{host, "localhost"}
			certificate.KeyUsage = x509.KeyUsageDigitalSignature
			// etcd's HTTP interface connects to etcd itself with it, as a client.
			certificate.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, certificate, ca, &key.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return nil, err
		}
		data[name+".crt"] = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		data[name+".key"] = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	}
	return data, nil
}

// KeepStorage says how full the etcd of a cluster is, and brings one back that was full and has room again: etcd
// gives freed room back only when it is defragmented, and takes no writes until its alarm is turned off. Such a
// cluster answers nothing for a moment. A cluster in the shared etcd is left alone.
func (c *ControlPlanes) KeepStorage(ctx context.Context, id string) (string, error) {
	secret, err := c.client.Resource(secrets).Namespace(c.namespace).Get(ctx, etcdName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read etcd's certificate: %w", err)
	}
	client, err := etcdClient(secret)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	storage, err := keepEtcd(ctx, client, "https://"+c.etcdHost(id)+":"+strconv.Itoa(etcdPort))
	if err != nil && readonly.On() {
		// All that could be missed is making room, and one broken cluster must not keep the database from being restored.
		err = readonly.Impossible(err)
	}
	return storage, err
}

func etcdClient(secret *unstructured.Unstructured) (*http.Client, error) {
	files := map[string][]byte{}
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		value, _, _ := unstructured.NestedString(secret.Object, "data", name)
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, errors.New("etcd's certificate cannot be decoded") // the error would hold a part of it
		}
		files[name] = decoded
	}
	certificate, err := tls.X509KeyPair(files["tls.crt"], files["tls.key"])
	if err != nil {
		return nil, errors.New("etcd's certificate cannot be used")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(files["ca.crt"]) {
		return nil, errors.New("etcd's CA cannot be used")
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{certificate}, RootCAs: roots, MinVersion: tls.VersionTLS12,
	}}}, nil
}

type etcdStatus struct {
	Header struct {
		MemberID string `json:"member_id"`
	} `json:"header"`
	Size  int64 `json:"dbSize,string"`
	InUse int64 `json:"dbSizeInUse,string"`
	Quota int64 `json:"dbSizeQuota,string"`
}

func keepEtcd(ctx context.Context, client *http.Client, url string) (string, error) {
	call := func(what, body string, out any) error { // it does not go through a client of readonly.Wrap
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v3/maintenance/"+what, bytes.NewReader([]byte(body)))
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err != nil {
			return fmt.Errorf("etcd %s: %w", what, err)
		}
		defer func() { _ = response.Body.Close() }()
		answer, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if err != nil {
			return fmt.Errorf("etcd %s: %w", what, err)
		}
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("etcd %s: %d: %.200q", what, response.StatusCode, answer)
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(answer, out); err != nil {
			return fmt.Errorf("etcd %s: %w", what, err)
		}
		return nil
	}
	var status etcdStatus
	var alarms struct {
		Alarms []struct {
			Alarm string `json:"alarm"`
		} `json:"alarms"`
	}
	if err := call("status", "{}", &status); err != nil {
		return "", err
	}
	if err := call("alarm", "{}", &alarms); err != nil { // GET, for every member
		return "", err
	}
	full := false
	for _, a := range alarms.Alarms {
		full = full || a.Alarm == "NOSPACE"
	}
	if status.Quota <= 0 {
		return "", errors.New("etcd has no quota")
	}
	// Room for some writes, or it would be full again at once.
	roomy := func(size int64) bool { return size < status.Quota/10*9 }
	if (full && roomy(status.InUse) && !roomy(status.Size)) || status.Size-status.InUse > status.Quota/4 {
		if readonly.On() {
			readonly.Would("call", "defragment of %s", url)
			status.Size = status.InUse
		} else if err := call("defragment", "{}", nil); err != nil {
			return "", err
		} else if err := call("status", "{}", &status); err != nil {
			return "", err
		}
	}
	if full && roomy(status.Size) {
		if readonly.On() {
			readonly.Would("call", "end of the alarm of %s", url)
		} else if err := call("alarm", `{"action":"DEACTIVATE","memberID":"`+status.Header.MemberID+`","alarm":"NOSPACE"}`, nil); err != nil {
			return "", err
		}
		full = false
	}
	switch {
	case full:
		return domain.KubernetesStorageFull, nil
	case status.InUse >= status.Quota/10*8:
		return domain.KubernetesStorageHigh, nil
	}
	return "", nil
}
