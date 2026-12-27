package domain

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestPlanKubernetesWorkers(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	// o and n are ready workers of the old and the new version, O and N ones that are not, c one that has yet to
	// join, x one that never did, b one of the new version that broke, r one that is ready since just now, d one that goes, and D
	// one that should have gone long ago. p is a ready one to be replaced, q one that has not been ready for a while, and
	// s one that is not since just now. Later ones are newer.
	cluster := func(count int, workers string) KubernetesCluster {
		c := KubernetesCluster{Version: "v2", WorkerCount: count}
		for i, kind := range workers {
			w := KubernetesWorker{ID: fmt.Sprintf("%c%d", kind, i), Version: "v2", Joined: true, Ready: true, ReadySince: now.Add(-time.Hour), CreatedAt: now.Add(time.Duration(i-20) * time.Minute)}
			switch kind {
			case 'o':
				w.Version = "v1"
			case 'P':
				w.Version, w.Replacing = "v1", true
			case 'O':
				w.Version, w.Ready = "v1", false
			case 'N':
				w.Ready, w.NotReadySince = false, now
			case 'b':
				w.Ready, w.NotReadySince = false, now.Add(-time.Hour)
			case 'c':
				w.Joined, w.Ready = false, false
			case 'x':
				w.Joined, w.Ready, w.CreatedAt = false, false, now.Add(-time.Hour)
			case 'p':
				w.Replacing = true
			case 'q':
				w.Replacing, w.Ready, w.NotReadySince = true, false, now.Add(-2*time.Minute)
			case 's':
				w.Replacing, w.Ready, w.NotReadySince = true, false, now
			case 'r':
				w.ReadySince = now.Add(-KubernetesRepairTimeout)
			case 'd':
				w.DeletingAt = now.Add(time.Second - KubernetesLeaveTimeout)
			case 'D':
				w.DeletingAt = now.Add(-KubernetesLeaveTimeout)
			}
			c.Workers = append(c.Workers, w)
		}
		return c
	}
	for _, c := range []struct {
		name, workers string
		count, add    int
		remove        []string
	}{
		{"nothing to do", "nn", 2, 0, nil},
		{"none wanted", "", 0, 0, nil},
		{"first ones", "", 2, 2, nil},
		{"more", "nc", 3, 1, nil},
		{"one goes, one comes", "nd", 2, 1, nil},
		{"fewer: the newest", "nnn", 1, 0, []string{"n2", "n1"}},
		{"fewer: one that is not ready first", "Nnn", 2, 0, []string{"N0"}},
		{"none left", "no", 0, 0, []string{"o1", "n0"}},
		{"never joined: another in its place", "nx", 2, 1, []string{"x1"}},
		{"replaced after that", "nd", 2, 1, nil},
		{"upgrade: one more first", "oo", 2, 1, nil},
		{"upgrade: the new one is not ready", "ooc", 2, 0, nil},
		{"upgrade: an old one goes", "oon", 2, 0, []string{"o1"}},
		{"upgrade: wait until it has gone", "odn", 2, 0, nil},
		{"upgrade: the last", "on", 2, 1, nil},
		{"upgrade: done", "nn", 2, 0, nil},
		{"upgrade: the new one broke", "oN", 2, 0, nil},
		{"upgrade: the new one never joined", "oox", 2, 0, []string{"x2"}},
		{"upgrade: the old one that is not ready first", "Oon", 2, 0, []string{"O0"}},
		{"upgrade and fewer at once", "oooc", 1, 0, []string{"o2", "o1"}},
		{"upgrade and fewer: the only ready one stays", "occ", 1, 0, []string{"c2"}},
		{"upgrade and fewer: enough ready ones stay", "ooocc", 3, 0, []string{"c4"}},
		{"upgrade: a new one broke, more are wanted", "obn", 3, 1, []string{"b1"}},
		{"upgrade: a new one broke, enough without it", "obn", 2, 0, []string{"b1"}},
		{"one broke", "nb", 2, 1, []string{"b1"}},
		{"one broke while another goes", "nbd", 2, 0, nil},
		{"all broke", "bb", 2, 0, nil},
		{"the only one broke", "b", 1, 0, nil},
		{"one more was asked for in its place", "bn", 2, 1, []string{"b0"}},
		{"all were away and one is back", "rb", 2, 0, nil},
		{"one broke while another cannot go", "nnbD", 3, 1, []string{"b2"}},
		{"upgrade: one cannot go", "onD", 2, 1, nil},
		{"upgrade: one cannot go, the new one is there", "oonD", 2, 0, []string{"o1"}},
		{"replace: one more first", "np", 2, 1, nil},
		{"replace: the new one is not ready", "npc", 2, 0, nil},
		{"replace: it goes", "npn", 2, 0, []string{"p1"}},
		{"replace: the only one", "p", 1, 1, nil},
		{"replace: not ready, so at once", "nq", 2, 1, []string{"q1"}},
		{"replace: the only one, not ready", "q", 1, 1, []string{"q0"}},
		{"replace: not ready for a moment, so one more first", "s", 1, 1, nil},
		{"replace: beside others that broke", "bq", 2, 1, []string{"q1"}},
		{"replace: one at a time", "qq", 2, 1, []string{"q0"}},
		{"replace: one at a time, while the first goes", "dq", 2, 1, nil},
		{"replace: the next waits for the new one", "qc", 2, 0, nil},
		{"replace: all, one at a time", "pp", 2, 1, nil},
		{"replace: fewer are wanted", "nnp", 2, 0, []string{"p2"}},
		{"replace: not after all, and the new one goes", "nnc", 2, 0, []string{"c2"}},
		{"replace: an upgrade does it", "Pp", 2, 1, nil},
		{"one that cannot go is not replaced twice", "nnD", 2, 0, nil},
		{"no more than half too many with those that go", "dddddddddddd", 10, 4, nil},
		{"nor for a small cluster", "ddddddddddd", 2, 0, nil},
		{"others that cannot go do not keep it short", "ddd", 2, 2, nil},
		{"nor a larger one", "nnnnnnnnnnnndddddddd", 20, 8, nil},
		{"upgrade of a single worker", "o", 1, 1, nil},
	} {
		add, remove := PlanKubernetesWorkers(cluster(c.count, c.workers), now)
		if add != c.add || !slices.Equal(remove, c.remove) {
			t.Errorf("%s: add %d remove %v, want %d %v", c.name, add, remove, c.add, c.remove)
		}
	}
}

// However the workers are when some are to be replaced, all of these are in the end, and no ready one goes too early.
func TestPlanKubernetesReplacementEnds(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 1000 {
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		c := KubernetesCluster{Version: "v1", WorkerCount: 1 + random.IntN(5)}
		begin, ready := "", 0
		for i := range c.WorkerCount {
			since := now.Add(-time.Duration(random.IntN(20)) * time.Minute)
			w := KubernetesWorker{ID: fmt.Sprint("old", i), Version: "v1", Joined: true, Ready: random.IntN(2) == 0, Replacing: random.IntN(2) == 0, CreatedAt: now.Add(-time.Hour)}
			if w.Ready {
				w.ReadySince = since
				ready++
			} else {
				w.NotReadySince = since
			}
			begin += fmt.Sprintf(" ready %v replacing %v since %s,", w.Ready, w.Replacing, now.Sub(since))
			c.Workers = append(c.Workers, w)
		}
		made := 0
		for range 8 * 60 {
			add, remove := PlanKubernetesWorkers(c, now)
			c.Workers = slices.DeleteFunc(c.Workers, func(w KubernetesWorker) bool { return slices.Contains(remove, w.ID) })
			for range add {
				made++
				c.Workers = append(c.Workers, KubernetesWorker{ID: fmt.Sprint("new", made), Version: "v1", CreatedAt: now})
			}
			now = now.Add(time.Minute)
			fine := 0
			for i := range c.Workers {
				if w := &c.Workers[i]; !w.Joined && now.Sub(w.CreatedAt) >= 3*time.Minute {
					w.Joined, w.Ready, w.ReadySince = true, true, now
				}
				if c.Workers[i].Ready {
					fine++
				}
			}
			if fine < ready || len(c.Workers) > c.WorkerCount+1 {
				t.Fatalf("%d ready of %d workers, from%s", fine, len(c.Workers), begin)
			}
		}
		if len(c.Workers) != c.WorkerCount || slices.ContainsFunc(c.Workers, func(w KubernetesWorker) bool { return w.Replacing }) {
			t.Fatalf("ends with %+v, from%s", c.Workers, begin)
		}
	}
}

func TestPlanKubernetesUpgradeEnds(t *testing.T) {
	now := time.Now()
	c := KubernetesCluster{Version: "v2", WorkerCount: 3}
	for i := range 3 {
		c.Workers = append(c.Workers, KubernetesWorker{ID: fmt.Sprint("old", i), Version: "v1", Joined: true, Ready: true, CreatedAt: now})
	}
	for round := range 20 {
		add, remove := PlanKubernetesWorkers(c, now)
		if add == 0 && len(remove) == 0 {
			if len(c.Workers) != 3 || slices.ContainsFunc(c.Workers, func(w KubernetesWorker) bool { return w.Version != "v2" }) {
				t.Errorf("stops with %+v", c.Workers)
			}
			return
		}
		c.Workers = slices.DeleteFunc(c.Workers, func(w KubernetesWorker) bool { return slices.Contains(remove, w.ID) })
		for range add {
			c.Workers = append(c.Workers, KubernetesWorker{ID: fmt.Sprint("new", round), Version: "v2", Joined: true, Ready: true, CreatedAt: now})
		}
		if len(c.Workers) < 3 || len(c.Workers) > 4 {
			t.Fatalf("round %d has %d workers", round, len(c.Workers))
		}
	}
	t.Error("does not end")
}

// A worker that goes still has its address, and another comes in its place.
func TestKubernetesAddressesToCome(t *testing.T) {
	now := time.Now()
	c := KubernetesCluster{Version: "v1.36.0", WorkerCount: 3, Workers: []KubernetesWorker{
		{ID: "a", Version: "v1.36.0", Joined: true, Ready: true}, {ID: "b", Version: "v1.36.0", DeletingAt: now}, {ID: "c", Version: "v1.36.0", DeletingAt: now},
	}}
	add, _ := PlanKubernetesWorkers(c, now)
	if n := c.AddressesToCome(func(string) bool { return true }); n != 2 || n != add {
		t.Errorf("%d addresses to come, %d workers planned", n, add)
	}
}
