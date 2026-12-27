package domain

import "time"

// VMUsageEvery is how often the use of the VMs is read, and VMUsageKept how long it is kept: the longest range that is
// shown and a little more.
const (
	VMUsageEvery = time.Minute
	VMUsageKept  = 25 * time.Hour
)

// vmUsageGap is how far apart two readings may be for the time between them to count as known.
const vmUsageGap = 150 * time.Second

// VMUsageSample is what a running VM has used at one moment. All but MemoryUsed count up from when it was started. What
// could not be read is nil, never 0.
type VMUsageSample struct {
	VMID        string
	StartedAt   time.Time
	VCPUs       int
	CPUNanos    *int64
	MemoryUsed  *int64
	DiskRead    *int64
	DiskWritten *int64
	NetReceived *int64
	NetSent     *int64
}

// VMUsageReading is what one round of reading the cluster found of a VM: no Sample when it was not running.
type VMUsageReading struct {
	At     time.Time
	Sample *VMUsageSample
}

type VMUsageState string

const (
	VMUsageKnown  VMUsageState = "ok"
	VMUsageOff    VMUsageState = "off"
	VMUsageUnread VMUsageState = "unread" // nobody read it, or it did not tell
)

// VMUsagePoint is the average over a step that begins At. What is not known is nil. The rates are bytes a second.
type VMUsagePoint struct {
	At          time.Time    `json:"at"`
	State       VMUsageState `json:"state"`
	CPUPercent  *float64     `json:"cpuPercent"`
	MemoryBytes *float64     `json:"memoryBytes"`
	DiskRead    *float64     `json:"diskRead"`
	DiskWritten *float64     `json:"diskWritten"`
	NetReceived *float64     `json:"netReceived"`
	NetSent     *float64     `json:"netSent"`
}

const vmUsageMeasures = 6

// vmUsageStep collects what is known of one step.
type vmUsageStep struct {
	sum   [vmUsageMeasures]float64
	known [vmUsageMeasures]time.Duration
	off   time.Duration
}

// VMUsagePoints works out the average of every step from from up to to. readings are in order and may begin before from.
// Each tells of the time since the one before it. A step has an average when at least half of it is known, made from the
// part that is; else it says why most of the rest is not.
func VMUsagePoints(readings []VMUsageReading, from, to time.Time, step time.Duration) []VMUsagePoint {
	steps := make([]vmUsageStep, max(0, int(to.Sub(from)/step)))
	for i := 1; i < len(readings); i++ {
		before, now := readings[i-1], readings[i]
		elapsed := now.At.Sub(before.At)
		if elapsed <= 0 || elapsed > vmUsageGap {
			continue
		}
		averages, off := vmUsageBetween(before.Sample, now.Sample, elapsed)
		for n := max(0, int(before.At.Sub(from)/step)); n < len(steps); n++ {
			begin := from.Add(time.Duration(n) * step)
			if !begin.Before(now.At) {
				break
			}
			part := earlier(now.At, begin.Add(step)).Sub(later(before.At, begin))
			if part <= 0 {
				continue
			}
			if off {
				steps[n].off += part
			}
			for m, average := range averages {
				if average != nil {
					steps[n].sum[m] += *average * part.Seconds()
					steps[n].known[m] += part
				}
			}
		}
	}
	points := make([]VMUsagePoint, len(steps))
	for n, s := range steps {
		p := VMUsagePoint{At: from.Add(time.Duration(n) * step), State: VMUsageUnread}
		if 2*s.off > step {
			p.State = VMUsageOff
		}
		for m, into := range [vmUsageMeasures]**float64{&p.CPUPercent, &p.MemoryBytes, &p.DiskRead, &p.DiskWritten, &p.NetReceived, &p.NetSent} {
			if 2*s.known[m] >= step {
				average := s.sum[m] / s.known[m].Seconds()
				*into, p.State = &average, VMUsageKnown
			}
		}
		points[n] = p
	}
	return points
}

// vmUsageBetween is the average use between two readings. off says that the VM was not running for all of that time.
func vmUsageBetween(before, now *VMUsageSample, elapsed time.Duration) (averages [vmUsageMeasures]*float64, off bool) {
	if now == nil || before == nil || !before.StartedAt.Equal(now.StartedAt) {
		return averages, true
	}
	rate := func(a, b *int64, scale float64) *float64 {
		// One that went down was started anew without our knowing, as when a VM moves to another node.
		if a == nil || b == nil || *b < *a {
			return nil
		}
		value := float64(*b-*a) / elapsed.Seconds() * scale
		return &value
	}
	if now.VCPUs > 0 {
		averages[0] = rate(before.CPUNanos, now.CPUNanos, 100/float64(time.Second)/float64(now.VCPUs))
		// What the hypervisor spends on the VM counts too, so it can be a little more than all its vCPUs.
		if averages[0] != nil {
			*averages[0] = min(*averages[0], 100)
		}
	}
	if now.MemoryUsed != nil {
		used := float64(*now.MemoryUsed)
		averages[1] = &used
	}
	averages[2] = rate(before.DiskRead, now.DiskRead, 1)
	averages[3] = rate(before.DiskWritten, now.DiskWritten, 1)
	averages[4] = rate(before.NetReceived, now.NetReceived, 1)
	averages[5] = rate(before.NetSent, now.NetSent, 1)
	return averages, false
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
