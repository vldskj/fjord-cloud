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
