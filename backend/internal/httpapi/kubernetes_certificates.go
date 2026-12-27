package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

const (
	kubernetesCertificatesInterval = 10 * time.Minute
	// kubernetesCertificatesRetry is the interval after a look that failed.
	kubernetesCertificatesRetry   = time.Minute
	kubernetesCertificatesTimeout = 5 * time.Second
	// kubernetesCertificatesKept is how long the end that was read counts when it cannot be read again.
	kubernetesCertificatesKept = time.Hour
	// kubernetesCertificatesLog is how often the log tells of certificates that end soon.
	kubernetesCertificatesLog = 24 * time.Hour
)

type certificatesEnd struct{ read, end time.Time }

type certificatesLook struct {
	next, logged time.Time
	err          error
}

// lookAtCertificates reads when the certificates of a cluster end that nobody renews, and tells the log when that is soon.
func (s *KubernetesSync) lookAtCertificates(ctx context.Context, k domain.KubernetesCluster) error {
	if k.Deleting || readonly.On() { // it changes nothing, so it must not keep a list from being complete
		return nil
	}
	look, now := s.certificatesLook[k.ID], time.Now()
	if now.Before(look.next) {
		return look.err
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesCertificatesTimeout)
	defer cancel()
	end, err := s.k.ControlPlanes.CertificatesEnd(ctx, k.ID)
	look.next, look.err = now.Add(kubernetesCertificatesInterval), nil
	if err != nil {
		look.next = now.Add(kubernetesCertificatesRetry)
		if !errors.Is(err, kubevirt.ErrNoKubeconfig) { // it is still being made, or the workers' step says so
			look.err = fmt.Errorf("certificates: %w", err)
		}
	} else {
		s.mu.Lock()
		s.certificates[k.ID] = certificatesEnd{read: now, end: end}
		s.mu.Unlock()
		if end.Sub(now) < domain.KubernetesCertificateNotice && now.Sub(look.logged) >= kubernetesCertificatesLog {
			log.Printf("kubernetes cluster %s: a certificate that nobody renews ends at %s", k.ID, end.UTC().Format(time.RFC3339))
			look.logged = now
		}
	}
	s.certificatesLook[k.ID] = look
	return look.err
}

// certificatesOf is nil when there is nothing to tell. That the end is not known must not look like that.
func (s *KubernetesSync) certificatesOf(k *domain.KubernetesCluster) *domain.KubernetesCertificates {
	s.mu.Lock()
	defer s.mu.Unlock()
	known, ok := s.certificates[k.ID]
	switch {
	case !ok && k.RunningVersion == "": // it is still being made, or its state is not known either
		return nil
	case !ok || time.Since(known.read) > kubernetesCertificatesKept:
		return &domain.KubernetesCertificates{}
	case time.Until(known.end) < domain.KubernetesCertificateNotice:
		return &domain.KubernetesCertificates{EndsAt: &known.end}
	}
	return nil
}
