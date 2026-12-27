package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// The read-only list decides whether a restored database is let at the cluster. What a round failed at, or has not come
// to, must not be taken for looked at.

// lookAtAll is what the API does for the "disks" of the list.
func (e *snapEnv) lookAtAll(t *testing.T, within time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	return LookAndSettle(ctx, func(ctx context.Context) error {
		for _, what := range []string{"volumes", "vms"} {
			answer := httptest.NewRecorder()
			if e.router.ServeHTTP(answer, httptest.NewRequestWithContext(ctx, "GET", "/api/v1/projects/platform/"+what, nil)); answer.Code != 200 {
				t.Errorf("GET %s: %d", what, answer.Code)
			}
		}
		return nil
	})
}

func TestALookAtEverythingFailsWithWhatItSettles(t *testing.T) {
	refuse := func(context.Context, string) error { return errors.New("no connection") }
	for name, c := range map[string]struct {
		prepare func(e *snapEnv, vol, snap string)
		want    string
	}{
		"a stale disk stays": {func(e *snapEnv, vol, _ string) {
			e.prov.reverts.hang = refuse
			e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, StaleDisks: []int{0}}
			e.store.volumes[0].DiskGeneration = 1
		}, "stale disk 0: no connection"},
		"the old disk of a revert stays": {func(e *snapEnv, vol, snap string) {
			e.revert(t, vol, snap)
			e.prov.reverts.hang = refuse
			e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
		}, "old disk 0: no connection"},
		"the disk of a failed revert stays": {func(e *snapEnv, vol, snap string) {
			e.revert(t, vol, snap)
			e.prov.reverts.hang = refuse
			e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertFailed}
		}, "failed revert disk"},
		"a panic": {func(e *snapEnv, vol, snap string) {
			e.revert(t, vol, snap)
			e.prov.reverts.hang = func(context.Context, string) error { panic("broken disk") }
			e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
		}, "panic: broken disk"},
		"a VM's stale disk stays": {func(e *snapEnv, _, _ string) {
			e.stoppedVM()
			e.store.vms[e.store.findVM("platform", testVM)].RootDiskGeneration = 1
			e.prov.roots.hang = refuse
			e.snaps.roots = map[string]kubevirt.RootDiskState{testVM: {Ready: true, StaleDisks: []int{0}}}
		}, "stale root disk 0: no connection"},
		"the volumes' states are not read": {func(e *snapEnv, _, _ string) { e.states[unreadableStates] = kubevirt.VolumeState{} }, "read volume states"},
		"the VMs' states are not read":     {func(e *snapEnv, _, _ string) { e.snaps.rootsErr = errors.New("no connection") }, "read root disk states: no connection"},
		"nothing to settle":                {func(*snapEnv, string, string) {}, ""},
		"all settled": {func(e *snapEnv, vol, snap string) {
			e.revert(t, vol, snap)
			e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSnapEnv()
			vol, snap := e.readySnapshot(t, "data-01")
			c.prepare(e, vol, snap)
			if err := e.lookAtAll(t, 5*time.Second); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestTheListWaitsForATryAtEveryDeletedVM(t *testing.T) {
	loop, store, provisioner := newStuckDeleteLoop("platform-a")
	loop.timeout = 50 * time.Millisecond
	summary := func(rounds int) string {
		return readOnlySummary(t, []string{"vm delete sync"}, func() {
			for range rounds {
				loop.settle()
				loop.round(t.Context())
			}
		})
	}
	if got := summary(1); !strings.Contains(got, "vm delete sync has not looked yet") {
		t.Errorf("before the first try ended: %s", got)
	}
	if got := summary(1); !strings.Contains(got, "NOT complete: vm delete sync: vm platform-a: ") {
		t.Errorf("after it failed: %s", got)
	}
	loop.settle()
	delete(provisioner.stuck, "platform-a")
	if got := summary(2); !strings.Contains(got, "the list is complete") || store.has("platform-a") {
		t.Errorf("after it went: %s", got)
	}
}

type keepsAddresses struct{ *recordingNetworkProvisioner }

func (keepsAddresses) ReleaseAddress(context.Context, domain.Subnet, string) error {
	return errors.New("no connection")
}

// The VM's record goes before its address, so no later round comes back to an address that was not given back.
func TestAnAddressNotGivenBackStaysOnTheList(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "one", ProjectID: "platform", SubnetID: "a", Status: domain.VirtualMachineDeleting}}
	f.store.chosenIPs = map[string]string{"one": "10.0.0.9"}
	f.deps.StatusReader = fakeStatusReader{}
	_, _, _, _, _, loop, _, _, _ := NewRouterWithSyncs(f.deps)
	loop.network = keepsAddresses{}
	got := readOnlySummary(t, []string{"vm delete sync"}, func() {
		for range 3 {
			loop.round(t.Context())
			loop.settle()
		}
	})
	if len(f.store.vms) != 0 || !strings.Contains(got, "NOT complete: ") || !strings.Contains(got, "10.0.0.9 in subnet a: no connection") {
		t.Errorf("%d VMs left: %s", len(f.store.vms), got)
	}
}

func TestALoadBalancerThatWaitsForAnAddressIsNotDone(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips["platform-vm"] = ""
	_, f.sync, _, _, _, _, _, _, _ = NewRouterWithSyncs(f.deps) // the API restarts
	rounds := func(n int) string {
		return readOnlySummary(t, []string{"load balancer sync"}, func() {
			for range n {
				f.sync.round(t.Context())
				f.sync.retries.failed = nil // its pauses are shorter than the time between rounds
			}
		})
	}
	if got := rounds(1); !strings.Contains(got, "NOT complete: load balancer sync: ") {
		t.Errorf("while it waits: %s", got)
	}
	if got := rounds(3); !strings.Contains(got, "the list is complete") {
		t.Errorf("once written: %s", got)
	}
}

// What a script holds up is not in the list: a cluster that is to be deleted would go once the script is done.
func TestAClusterThatAScriptHoldsIsNotDone(t *testing.T) {
	for name, hold := range map[string]func(f kubernetesFixture){
		"locked by restore-cluster.sh": func(f kubernetesFixture) {
			f.k.held = &domain.KubernetesMaintenance{Script: "restore-cluster.sh", Since: time.Now()}
		},
		"no connection": func(f kubernetesFixture) { f.k.lockErr = errors.New("no connection") },
	} {
		for _, deleting := range []bool{false, true} {
			f := newKubernetesFixture(t).up()
			f.k.clusters[0].Deleting = deleting
			hold(f)
			logged := collectLog(t)
			readonly.Enable("kubernetes sync")
			f.loop.round(t.Context())
			readonly.Summarize()
			readonly.Disable()
			if got := logged.String(); !strings.Contains(got, "NOT complete") || !strings.Contains(got, name) {
				t.Errorf("%s, deleting %v: %s", name, deleting, got)
			}
		}
	}
}
