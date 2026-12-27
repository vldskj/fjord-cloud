package httpapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestSyncRoundPausesWhatKeepsFailing(t *testing.T) {
	now := time.Now()
	var retries syncRetries
	tried := 0
	// round has one failing thing and one that works.
	round := func(result error) map[string]error {
		r := retries.begin(now)
		r.try("a", func() error { tried++; return result })
		r.try("b", func() error { return nil })
		return r.end()
	}
	broken := errors.New("broken")
	var pauses []time.Duration
	for range 8 {
		before := tried
		var waited time.Duration
		for ; tried == before; now, waited = now.Add(time.Second), waited+time.Second {
			// While it pauses it still counts as failing, so that nothing says it works again.
			if failures := round(broken); !errors.Is(failures["a"], broken) || len(failures) != 1 {
				t.Fatalf("failures %v", failures)
			}
		}
		pauses = append(pauses, waited-time.Second)
	}
	want := []time.Duration{0, 0, 0, 9 * time.Second, 19 * time.Second, 39 * time.Second, 59 * time.Second, 59 * time.Second}
	if !slices.Equal(pauses, want) {
		t.Errorf("paused %v, want %v", pauses, want)
	}

	now = now.Add(time.Hour)
	if failures := round(nil); len(failures) != 0 {
		t.Errorf("failures %v", failures)
	}
	before := tried
	for range 3 {
		round(broken)
	}
	if tried-before != 3 {
		t.Errorf("after it worked again it was tried %d times of 3", tried-before)
	}
}

func TestInGroups(t *testing.T) {
	var mu sync.Mutex
	running, most, order := map[string]int{}, 0, map[string][]int{}
	var items []int
	for i := range 40 {
		items = append(items, i)
	}
	group := func(i int) string { return fmt.Sprint(i % 8) }
	full := make(chan struct{}) // closed once as many run as may
	inGroups(items, group, func(i int) {
		mu.Lock()
		running[group(i)]++
		if running[group(i)] > 1 {
			t.Errorf("two of group %s at a time", group(i))
		}
		order[group(i)] = append(order[group(i)], i)
		n := 0
		for _, r := range running {
			n += r
		}
		if most < syncParallel && n >= syncParallel {
			close(full)
		}
		most = max(most, n)
		mu.Unlock()
		select {
		case <-full:
		case <-time.After(patience):
		}
		time.Sleep(5 * time.Millisecond) // for one more than allowed to begin
		mu.Lock()
		running[group(i)]--
		mu.Unlock()
	})
	if most != syncParallel {
		t.Errorf("%d at a time", most)
	}
	for g, of := range order {
		if len(of) != 5 || !slices.IsSorted(of) {
			t.Errorf("group %s: %v", g, of)
		}
	}
	inGroups(nil, group, func(int) { t.Error("called for nothing") })
}

// stuckDNS never finishes the first VPC's DNS server while the others are not done.
type stuckDNS struct {
	*recordingNetworkProvisioner
	mu     sync.Mutex
	done   int
	others chan struct{}
}

func (p *stuckDNS) ApplyVPCDNS(ctx context.Context, d domain.VPCDNS, _ []domain.DNSRecord) error {
	if d.Network.ID == "vpc-0" {
		select {
		case <-p.others:
		case <-time.After(patience):
			return errors.New("the others wait for this one")
		}
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done++; p.done == 5 {
		close(p.others)
	}
	return nil
}

func TestDNSSyncOfManyVPCs(t *testing.T) {
	f := newDNSFixture()
	f.store.networks = nil
	for i := range 6 {
		id := fmt.Sprint("vpc-", i)
		f.store.networks = append(f.store.networks, domain.Network{ID: id, ProjectID: fmt.Sprint("project-", i)})
		f.store.subnets = append(f.store.subnets, domain.Subnet{ID: "subnet-" + id, NetworkID: id})
		if err := f.store.SaveVPCDNS(context.Background(), id, "subnet-"+id, "10.0.0.252"); err != nil {
			t.Fatal(err)
		}
	}
	p := &stuckDNS{recordingNetworkProvisioner: f.np, others: make(chan struct{})}
	f.deps.NetworkProvisioner = p
	f.restart()
	f.sync.dns.deps.NetworkStatusReader = nil // whose fake is for one at a time
	f.sync.round(context.Background())
	if failures := f.sync.failures.logged; len(failures) != 0 || p.done != 5 {
		t.Errorf("%d done, failures %v", p.done, failures)
	}
}

func TestDNSSyncReadsTheAddressesOnce(t *testing.T) {
	f := newDNSFixture("a")
	f.sync.round(context.Background())
	f.store.networks = append(f.store.networks, domain.Network{ID: "other-app", ProjectID: "other"})
	f.store.subnets = append(f.store.subnets, domain.Subnet{ID: "o", ProjectID: "other", NetworkID: "other-app", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1"})
	f.sync.round(context.Background())
	f.reads = nil
	f.sync.round(context.Background())
	if !slices.Equal(f.reads, []string{""}) {
		t.Errorf("read the addresses of %q", f.reads)
	}

	// Looking at the servers again after a while needs no more.
	f.sync.dns.applied.Range(func(id, value any) bool {
		applied := value.(dnsApplied)
		applied.at = time.Now().Add(-dnsReapplyInterval)
		f.sync.dns.applied.Store(id, applied)
		return true
	})
	f.reads = nil
	f.calls()
	f.sync.round(context.Background())
	if calls := f.calls(); len(calls) != 2 || !slices.Equal(f.reads, []string{""}) {
		t.Errorf("wrote %q, read the addresses of %q", calls, f.reads)
	}
}
