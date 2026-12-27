package httpapi

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

func TestKubernetesCertificatesThatEnd(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newKubernetesFixture(t).up()
	// look lets the loop look again, or for the first time.
	look := func() {
		clear(f.loop.certificatesLook)
		f.loop.round(t.Context())
	}
	sees := func(when, user, want string) {
		t.Helper()
		for _, path := range []string{clusterPath, "/kubernetes-clusters"} {
			code, rec := f.as(user, http.MethodGet, path, "")
			got := rec.Body.String()
			if code != http.StatusOK || want == "" && strings.Contains(got, "certificates") || !strings.Contains(got, want) {
				t.Errorf("%s, %s of %s: %d %s; want %q", when, path, user, code, got, want)
			}
		}
	}
	const unknown = `"certificates":{"renewBy":null}`

	look()
	sees("in ten years", "root", "")
	f.k.certificatesEnd = time.Now().Add(366 * 24 * time.Hour)
	look()
	sees("in more than a year", "root", "")
	if strings.Contains(out.String(), "nobody renews") {
		t.Errorf("told too early: %s", &out)
	}

	f.k.certificatesEnd = time.Now().UTC().Truncate(time.Second).Add(364 * 24 * time.Hour)
	soon := `"certificates":{"renewBy":"` + f.k.certificatesEnd.Format(time.RFC3339) + `"}`
	look()
	sees("within a year", "root", soon)
	sees("within a year", "minji", "")
	for range 3 { // the log is told once a day
		last := f.loop.certificatesLook["k8s-prod"]
		last.next = time.Time{}
		f.loop.certificatesLook["k8s-prod"] = last
		f.loop.round(t.Context())
	}
	if got := strings.Count(out.String(), "k8s-prod: a certificate that nobody renews has to be renewed by "+f.k.certificatesEnd.Format(time.RFC3339)); got != 1 {
		t.Errorf("told the log %d times:\n%s", got, &out)
	}

	// What was read counts for a while. After that nobody knows.
	f.k.certificatesErr = errors.New("away")
	look()
	sees("just after it could be read", "root", soon)
	if !strings.Contains(out.String(), "certificates: away") {
		t.Errorf("the failure is not told: %s", &out)
	}
	last := f.loop.certificates["k8s-prod"]
	last.read = time.Now().Add(-2 * kubernetesCertificatesKept)
	f.loop.certificates["k8s-prod"] = last
	sees("long after it could be read", "root", unknown)
	sees("long after it could be read", "minji", "")
	delete(f.loop.certificates, "k8s-prod")
	sees("never read", "root", unknown)

	f.k.stateErr = errors.New("away")
	sees("nor its state", "root", "") // that is told already
}

func TestKubernetesCertificatesOfAClusterThatIsMade(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newKubernetesFixture(t)
	f.k.certificatesErr = kubevirt.ErrNoKubeconfig
	f.expect("POST", "/kubernetes-clusters", clusterBody, 201, "")
	f.loop.round(t.Context())
	if _, rec := f.as("root", http.MethodGet, clusterPath, ""); strings.Contains(rec.Body.String(), "certificates") {
		t.Errorf("%s", rec.Body)
	}
	if strings.Contains(out.String(), "certificates") {
		t.Errorf("%s", &out)
	}
}

// Looking changes nothing, so a look that fails must not keep the list of changes from being complete.
func TestKubernetesCertificatesReadOnly(t *testing.T) {
	f := newKubernetesFixture(t).up()
	clear(f.loop.certificatesLook)
	f.k.certificatesErr = errors.New("away")
	readonly.Enable()
	defer readonly.Disable()
	if err := f.loop.lookAtCertificates(t.Context(), f.k.clusters[0]); err != nil {
		t.Error(err)
	}
}

func TestKubernetesCertificatesOfADeletedCluster(t *testing.T) {
	f := newKubernetesFixture(t).up()
	if len(f.loop.certificates) != 1 || len(f.loop.certificatesLook) != 1 {
		t.Fatalf("%v, %v", f.loop.certificates, f.loop.certificatesLook)
	}
	f.expect("DELETE", clusterPath, "", 202, "")
	for range 5 {
		f.loop.round(t.Context())
	}
	if len(f.k.clusters) != 0 || len(f.loop.certificates) != 0 || len(f.loop.certificatesLook) != 0 {
		t.Errorf("%v, %v, %v", f.k.clusters, f.loop.certificates, f.loop.certificatesLook)
	}
}
