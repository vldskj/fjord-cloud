package domain

import (
	"fmt"
	"testing"
	"time"
)

func TestHostUsagePoints(t *testing.T) {
	start := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	n := func(v int64) *int64 { return &v }
	reading := func(minute int, answered bool, cpuSeconds, memory int64) HostUsageReading {
		r := HostUsageReading{At: start.Add(time.Duration(minute) * time.Minute), HostUsageSample: HostUsageSample{Host: "a", Answered: answered, Cores: 2}}
		if cpuSeconds >= 0 {
			r.CountedAt = &r.At
			r.CPUNanos, r.MemoryUsed, r.MemoryTotal = n(cpuSeconds*1e9), n(memory), n(100)
		}
		return r
	}
	readings := []HostUsageReading{
		reading(0, true, 100, 10), reading(1, true, 160, 20), // 60 s of 2 cores in a minute
		reading(2, true, 5, 30),                           // started again
		reading(3, false, -1, 0), reading(4, true, -1, 0), // did not answer, then told nothing
		reading(5, true, 10, 40), reading(6, true, 1000, 101), // more than there is
	}
	got := ""
	for _, p := range HostUsagePoints(readings, start, start.Add(7*time.Minute), time.Minute) {
		got += string(p.State)
		for _, v := range []*float64{p.CPUPercent, p.MemoryBytes, p.DiskBytes} {
			if v == nil {
				got += " -"
			} else {
				got += fmt.Sprintf(" %.0f", *v)
			}
		}
		got += "\n"
	}
	if want := "ok 50 20 -\nok - 30 -\noff - - -\noff - - -\nok - 40 -\nok 100 101 -\nunread - - -\n"; got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}

	now := readings[1].At.Add(30 * time.Second)
	if u := HostUsageNow(readings[:2], now); u == nil || *u.CPUPercent != 50 || *u.MemoryBytes != 20 || u.DiskBytes != nil {
		t.Errorf("now: %+v", u)
	}
	if u := HostUsageNow(readings[:1], now); u == nil || u.CPUPercent != nil || *u.MemoryBytes != 10 {
		t.Errorf("after one reading: %+v", u)
	}
	for name, u := range map[string]*HostUsage{
		"never read": HostUsageNow(nil, now), "too old": HostUsageNow(readings[:2], now.Add(3*time.Minute)), "no answer": HostUsageNow(readings[:4], readings[3].At),
	} {
		if u != nil {
			t.Errorf("%s: %+v", name, u)
		}
	}
}

// A kubelet tells what it counted up to 15 seconds ago, so the time between two counts is not that between two rounds.
func TestHostUsageByWhenItWasCounted(t *testing.T) {
	start := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name          string
		before, after time.Duration // when the two counts are from; -1 is not known
		used          time.Duration
		want          string
	}{
		{"the second is newer", -15 * time.Second, 60 * time.Second, 75 * time.Second, "50"},
		{"the second is older", 0, 45 * time.Second, 45 * time.Second, "50"},
		{"a clock that is an hour slow", -time.Hour, -time.Hour + time.Minute, time.Minute, "50"},
		{"the same count twice", 0, 0, 0, "-"},
		{"the clock was set back", 0, -time.Minute, time.Minute, "-"},
		{"the clock was set back a little less", 0, 5 * time.Second, time.Minute, "-"},
		{"the clock was set forward", 0, time.Hour, time.Minute, "-"},
		{"the first has no time", -1, time.Minute, time.Minute, "-"},
		{"the second has no time", 0, -1, time.Minute, "-"},
	} {
		n, zero, used := func(v int64) *int64 { return &v }, int64(0), int64(c.used)
		at := func(d time.Duration) *time.Time {
			if d == -1 {
				return nil
			}
			counted := start.Add(d)
			return &counted
		}
		readings := []HostUsageReading{
			{At: start, HostUsageSample: HostUsageSample{Answered: true, Cores: 2, CountedAt: at(c.before), CPUNanos: &zero, MemoryUsed: n(1)}},
			{At: start.Add(time.Minute), HostUsageSample: HostUsageSample{Answered: true, Cores: 2, CountedAt: at(c.after), CPUNanos: &used, MemoryUsed: n(2)}},
		}
		shown := func(cpu *float64) string {
			if cpu == nil {
				return "-"
			}
			return fmt.Sprintf("%.0f", *cpu)
		}
		now, point := HostUsageNow(readings, readings[1].At), HostUsagePoints(readings, start, start.Add(time.Minute), time.Minute)[0]
		if shown(now.CPUPercent) != c.want || shown(point.CPUPercent) != c.want || *now.MemoryBytes != 2 || *point.MemoryBytes != 2 {
			t.Errorf("%s: now %s, in the graph %s, want %s", c.name, shown(now.CPUPercent), shown(point.CPUPercent), c.want)
		}
	}
}
