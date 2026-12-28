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

// usageClockSlack is how much longer or shorter the time between two counts may be than that between the rounds that read
// them: a host counts every 15 seconds at the least, and a round may take 25. More means that a clock was set.
const usageClockSlack = 45 * time.Second

// VMUsageSample is what a running VM has used at one moment. All but MemoryUsed count up from when it was started. What
// could not be read is nil, never 0.
type VMUsageSample struct {
	VMID      string
	StartedAt time.Time
	VCPUs     int
	// CountedAt is when it was read: the counts are from then or up to 3 seconds before (KubeVirt keeps them that long).
	CountedAt   *time.Time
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

// usageMeasures is the most that is measured of anything.
const usageMeasures = 6

// usageAverages are the averages of each measure over some time; nil when not known.
type usageAverages [usageMeasures]*float64

// usageStep collects what is known of one step.
type usageStep struct {
	sum   [usageMeasures]float64
	known [usageMeasures]time.Duration
	off   time.Duration
}

// VMUsagePoints works out the average of every step from from up to to. readings are in order and may begin before from.
// Each tells of the time since the one before it. A step has an average when at least half of it is known, made from the
// part that is; else it says why most of the rest is not.
func VMUsagePoints(readings []VMUsageReading, from, to time.Time, step time.Duration) []VMUsagePoint {
	at := make([]time.Time, len(readings))
	for i, r := range readings {
		at[i] = r.At
	}
	steps := usageSteps(at, from, to, step, func(i int, elapsed time.Duration) (usageAverages, bool) {
		return vmUsageBetween(readings[i-1].Sample, readings[i].Sample, elapsed)
	})
	points := make([]VMUsagePoint, len(steps))
	for n, s := range steps {
		p := VMUsagePoint{At: from.Add(time.Duration(n) * step)}
		p.State = s.into(step, &p.CPUPercent, &p.MemoryBytes, &p.DiskRead, &p.DiskWritten, &p.NetReceived, &p.NetSent)
		points[n] = p
	}
	return points
}

// usageSteps spreads what is known between readings made at at over the steps from from up to to. between tells of the
// time between reading i-1 and i, and whether what is measured was off then.
func usageSteps(at []time.Time, from, to time.Time, step time.Duration, between func(i int, elapsed time.Duration) (usageAverages, bool)) []usageStep {
	steps := make([]usageStep, max(0, int(to.Sub(from)/step)))
	for i := 1; i < len(at); i++ {
		elapsed := at[i].Sub(at[i-1])
		if elapsed <= 0 || elapsed > vmUsageGap {
			continue
		}
		averages, off := between(i, elapsed)
		for n := max(0, int(at[i-1].Sub(from)/step)); n < len(steps); n++ {
			begin := from.Add(time.Duration(n) * step)
			if !begin.Before(at[i]) {
				break
			}
			part := earlier(at[i], begin.Add(step)).Sub(later(at[i-1], begin))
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
	return steps
}

// into writes the averages of a step of that length where they belong, in the order of the measures, and returns how
// the step is known.
func (s usageStep) into(step time.Duration, averages ...**float64) VMUsageState {
	state := VMUsageUnread
	if 2*s.off > step {
		state = VMUsageOff
	}
	for m, into := range averages {
		if 2*s.known[m] >= step {
			average := s.sum[m] / s.known[m].Seconds()
			*into, state = &average, VMUsageKnown
		}
	}
	return state
}

// countedFor is the time between two counts, which is not that between the rounds that read them. It is 0 when it is
// not known, and when both are the same count, read twice.
func countedFor(before, now *time.Time, rounds time.Duration) time.Duration {
	if before == nil || now == nil {
		return 0
	}
	counted := now.Sub(*before)
	if counted < 0 || (counted-rounds).Abs() > usageClockSlack {
		return 0
	}
	return counted
}

// usageRate is how much a count went up a second. One that went down was started anew without our knowing, as when a
// VM moves to another node.
func usageRate(before, now *int64, elapsed time.Duration) *float64 {
	if before == nil || now == nil || *now < *before || elapsed <= 0 {
		return nil
	}
	value := float64(*now-*before) / elapsed.Seconds()
	return &value
}

// cpuPercent is the share of all cpus that was used. What the hypervisor spends on a VM counts too, so it can be a
// little more than all its vCPUs.
func cpuPercent(before, now *int64, cpus int64, elapsed time.Duration) *float64 {
	rate := usageRate(before, now, elapsed)
	if rate == nil || cpus <= 0 {
		return nil
	}
	value := min(*rate/float64(time.Second)/float64(cpus)*100, 100)
	return &value
}

func asFloat(n *int64) *float64 {
	if n == nil {
		return nil
	}
	value := float64(*n)
	return &value
}

// vmUsageBetween is the average use between two readings. off says that the VM was not running for all of that time.
func vmUsageBetween(before, now *VMUsageSample, elapsed time.Duration) (averages usageAverages, off bool) {
	if now == nil || before == nil || !before.StartedAt.Equal(now.StartedAt) {
		return averages, true
	}
	elapsed = countedFor(before.CountedAt, now.CountedAt, elapsed)
	return usageAverages{
		cpuPercent(before.CPUNanos, now.CPUNanos, int64(now.VCPUs), elapsed),
		asFloat(now.MemoryUsed),
		usageRate(before.DiskRead, now.DiskRead, elapsed),
		usageRate(before.DiskWritten, now.DiskWritten, elapsed),
		usageRate(before.NetReceived, now.NetReceived, elapsed),
		usageRate(before.NetSent, now.NetSent, elapsed),
	}, false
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
