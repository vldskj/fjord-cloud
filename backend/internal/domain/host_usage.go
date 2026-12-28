package domain

import "time"

// HostUsageSample is what a host uses at one moment. What could not be read is nil, never 0.
type HostUsageSample struct {
	Host string
	// Answered says whether the host was there at all, whatever it told.
	Answered bool
	Cores    int64
	// CPUNanos counts up from when the host was started. The host counts now and then, and did so last at CountedAt, by
	// its own clock.
	CountedAt   *time.Time
	CPUNanos    *int64
	MemoryUsed  *int64
	MemoryTotal *int64
	DiskUsed    *int64
	DiskTotal   *int64
}

// HostUsageReading is what one round of reading the cluster found of a host.
type HostUsageReading struct {
	At time.Time
	HostUsageSample
}

// StorageUsage is how full a storage is. It is one host's word, whose certificate may not have
// been checked: it is for showing, and nothing may be refused or done by it.
type StorageUsage struct {
	Storage    string    `json:"-"` // its name
	At         time.Time `json:"at"`
	UsedBytes  int64     `json:"usedBytes"`
	TotalBytes int64     `json:"totalBytes"`
}

// HostUsage is what a host uses now. What is not known is nil.
type HostUsage struct {
	At               time.Time `json:"at"`
	CPUPercent       *float64  `json:"cpuPercent"`
	MemoryBytes      *int64    `json:"memoryBytes"`
	MemoryTotalBytes *int64    `json:"memoryTotalBytes"`
	DiskBytes        *int64    `json:"diskBytes"`
	DiskTotalBytes   *int64    `json:"diskTotalBytes"`
}

// HostUsagePoint is the average over a step that begins At. What is not known is nil.
type HostUsagePoint struct {
	At time.Time `json:"at"`
	// State is VMUsageOff while the host did not answer.
	State       VMUsageState `json:"state"`
	CPUPercent  *float64     `json:"cpuPercent"`
	MemoryBytes *float64     `json:"memoryBytes"`
	DiskBytes   *float64     `json:"diskBytes"`
}

// HostUsageNow works out what a host uses from its last readings, which are in order. It is nil when the last is from
// too long before now, or the host did not answer then.
func HostUsageNow(readings []HostUsageReading, now time.Time) *HostUsage {
	if len(readings) == 0 {
		return nil
	}
	last := readings[len(readings)-1]
	if !last.Answered || now.Sub(last.At) > vmUsageGap {
		return nil
	}
	usage := &HostUsage{At: last.At, MemoryBytes: last.MemoryUsed, MemoryTotalBytes: last.MemoryTotal, DiskBytes: last.DiskUsed, DiskTotalBytes: last.DiskTotal}
	if len(readings) > 1 {
		before := readings[len(readings)-2]
		if elapsed := last.At.Sub(before.At); elapsed > 0 && elapsed <= vmUsageGap {
			usage.CPUPercent = cpuPercent(before.CPUNanos, last.CPUNanos, last.Cores, countedFor(before.CountedAt, last.CountedAt, elapsed))
		}
	}
	return usage
}

// HostUsagePoints is VMUsagePoints for a host.
func HostUsagePoints(readings []HostUsageReading, from, to time.Time, step time.Duration) []HostUsagePoint {
	at := make([]time.Time, len(readings))
	for i, r := range readings {
		at[i] = r.At
	}
	steps := usageSteps(at, from, to, step, func(i int, elapsed time.Duration) (averages usageAverages, off bool) {
		before, now := readings[i-1], readings[i]
		if !before.Answered || !now.Answered {
			return averages, true
		}
		averages[0] = cpuPercent(before.CPUNanos, now.CPUNanos, now.Cores, countedFor(before.CountedAt, now.CountedAt, elapsed))
		averages[1], averages[2] = asFloat(now.MemoryUsed), asFloat(now.DiskUsed)
		return averages, false
	})
	points := make([]HostUsagePoint, len(steps))
	for n, s := range steps {
		p := HostUsagePoint{At: from.Add(time.Duration(n) * step)}
		p.State = s.into(step, &p.CPUPercent, &p.MemoryBytes, &p.DiskBytes)
		points[n] = p
	}
	return points
}
