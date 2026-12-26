package domain

import (
	"testing"
	"time"
)

func TestKubernetesWorkerCountChange(t *testing.T) {
	now := time.Now()
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	old := KubernetesWorker{Version: "v1.36.0", Joined: true, Ready: true, CreatedAt: ago(1000)}
	fresh := func(ready bool, minutes int) KubernetesWorker {
		return KubernetesWorker{Version: "v1.37.0", Joined: ready, Ready: ready, CreatedAt: ago(minutes)}
	}
	for _, test := range []struct {
		name    string
		running string
		upgrade int // minutes ago
		workers []KubernetesWorker
		want    string
	}{
		{"no upgrade", "v1.37.0", 500, []KubernetesWorker{fresh(true, 400)}, KubernetesCountAny},
		{"the control plane is not there yet", "v1.36.0", 500, []KubernetesWorker{old}, KubernetesCountNone},
		{"the first worker has time", "v1.37.0", 69, []KubernetesWorker{old, fresh(false, 5)}, KubernetesCountNone},
		{"no first worker", "v1.37.0", 71, []KubernetesWorker{old, fresh(false, 5)}, KubernetesCountFewer},
		{"the next one has time", "v1.37.0", 500, []KubernetesWorker{old, fresh(true, 69), fresh(false, 5)}, KubernetesCountNone},
		{"no next one", "v1.37.0", 500, []KubernetesWorker{old, fresh(true, 71), fresh(false, 5)}, KubernetesCountFewer},
	} {
		c := KubernetesCluster{Version: "v1.37.0", UpgradedAt: ago(test.upgrade), Workers: test.workers}
		if got := c.workerCountChange(&KubernetesControlPlaneState{Ready: true, Version: test.running}, now); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
		c.Deleting = true
		if got := c.workerCountChange(&KubernetesControlPlaneState{Ready: true, Version: test.running}, now); got != KubernetesCountNone {
			t.Errorf("%s, being deleted: %s", test.name, got)
		}
	}
}
