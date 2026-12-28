package domain

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

var usageStart = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// usage reads a VM of 2 vCPUs once a minute, a character each: a digit is that much use of all kinds since the last
// one, in tenths of its CPU, "x" is one that did not tell, "." is off, " " is no round at all, and "R" is a restart.
func usage(shift time.Duration, minutes string) []VMUsageReading {
	var readings []VMUsageReading
	var total int64
	started := usageStart.Add(-time.Hour)
	for i, c := range minutes {
		r := VMUsageReading{At: usageStart.Add(time.Duration(i)*time.Minute + shift)}
		counted := r.At.Add(time.Second)
		s := &VMUsageSample{StartedAt: started, VCPUs: 2, CountedAt: &counted}
		switch c {
		case ' ':
			continue
		case '.':
			s = nil
			total = 0
		case 'x':
		default:
			if c == 'R' {
				started, total = r.At.Add(-20*time.Second), 5
				s.StartedAt = started
			} else {
				total += int64(c - '0')
			}
			cpu, bytes, memory := total*12*int64(time.Second), total*60, int64(c)
			s.CPUNanos, s.MemoryUsed = &cpu, &memory
			s.DiskRead, s.DiskWritten, s.NetReceived, s.NetSent = &bytes, &bytes, &bytes, &bytes
		}
		r.Sample = s
		readings = append(readings, r)
	}
	return readings
}

// drawn shows points the same way: tenths of the CPU, "." for off and "x" for not known.
func drawn(t *testing.T, points []VMUsagePoint) string {
	t.Helper()
	var out strings.Builder
	for _, p := range points {
		switch {
		case p.State == VMUsageOff:
			out.WriteString(".")
		case p.State == VMUsageUnread:
			out.WriteString("x")
		case p.CPUPercent == nil:
			out.WriteString("m") // only the memory is known
		default:
			if p.DiskRead == nil || math.Abs(*p.DiskRead**p.CPUPercent-10**p.DiskRead**p.DiskRead) > 1e-6 {
				t.Errorf("at %s: cpu %v disk %v", p.At, *p.CPUPercent, p.DiskRead)
			}
			fmt.Fprintf(&out, "%.0f", *p.CPUPercent/10)
		}
		if p.State != VMUsageKnown && (p.CPUPercent != nil || p.MemoryBytes != nil || p.DiskRead != nil || p.DiskWritten != nil || p.NetReceived != nil || p.NetSent != nil) {
			t.Errorf("at %s: %s, but with a value", p.At, p.State)
		}
	}
	return out.String()
}

func TestVMUsageByMinute(t *testing.T) {
	for _, c := range []struct{ name, read, want string }{
		{"runs", "0123", "123"},
		{"idle is 0 and known", "0000", "000"},
		{"off, and the first minute after", "11..11", "1...1"},
		{"did not tell", "11x11", "1xm1"},
		{"the api was away", "11   11", "1xxxx1"},
		{"one round missed: the average of both minutes", "22 22", "2112"},
		{"started again between two readings", "11R11", "1.11"},
		{"nothing read", "", "xxx"},
	} {
		t.Run(c.name, func(t *testing.T) {
			readings, want := usage(0, c.read), c.want
			if got := drawn(t, VMUsagePoints(readings, usageStart, usageStart.Add(time.Duration(len(want))*time.Minute), time.Minute)); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestVMUsageOfMoreThanAllItsCPUs(t *testing.T) {
	readings := usage(0, "09")
	*readings[1].Sample.CPUNanos *= 2
	if p := VMUsagePoints(readings, usageStart, usageStart.Add(time.Minute), time.Minute)[0]; *p.CPUPercent != 100 {
		t.Errorf("%v", *p.CPUPercent)
	}
}

// Rounds are not at the full minute, and what is asked for begins and ends between them.
func TestVMUsageBetweenMinutes(t *testing.T) {
	readings := usage(20*time.Second, "0224466")
	points := VMUsagePoints(readings, usageStart.Add(time.Minute), usageStart.Add(6*time.Minute), time.Minute)
	for i, want := range []float64{20, 20*20./60 + 40*40./60, 40, 40*20./60 + 60*40./60, 60} {
		// The first is 20 seconds of the first pair and 40 of the second.
		if i >= len(points) || points[i].CPUPercent == nil || math.Abs(*points[i].CPUPercent-want) > 1e-6 {
			t.Errorf("minute %d: want %v, got %+v", i, want, points)
			break
		}
	}
}

// Half of a step is enough for an average, of the part that is known.
func TestVMUsageByFiveMinutes(t *testing.T) {
	for _, c := range []struct{ read, want string }{
		{"012345", "3"},
		{"4444..", "4"}, // 3 known, 2 off
		{"444...", "."}, // 2 known, 3 off
		{"44xxxx", "x"}, // 1 known
		{"44....", "."}, // 1 known, 4 off
		{"44.xx", "x"},  // no reason has more than half
		{"00000055555", "05"},
	} {
		n := time.Duration(len(c.want)) * 5 * time.Minute
		if got := drawn(t, VMUsagePoints(usage(0, c.read), usageStart, usageStart.Add(n), 5*time.Minute)); got != c.want {
			t.Errorf("%q: got %q, want %q", c.read, got, c.want)
		}
	}
}

// A VM that moved to another node counts from 0 again, though it was not started again.
func TestVMUsageThatWentDown(t *testing.T) {
	readings := usage(0, "5511")
	for _, r := range readings[2:] {
		*r.Sample.CPUNanos -= 100 * int64(time.Second)
	}
	points := VMUsagePoints(readings, usageStart, usageStart.Add(3*time.Minute), time.Minute)
	if points[1].CPUPercent != nil || points[1].State != VMUsageKnown || points[2].CPUPercent == nil {
		t.Errorf("%+v", points)
	}
}

// Without the driver in the guest only the memory is missing.
func TestVMUsageWithoutMemory(t *testing.T) {
	readings := usage(0, "11")
	readings[1].Sample.MemoryUsed = nil
	p := VMUsagePoints(readings, usageStart, usageStart.Add(time.Minute), time.Minute)[0]
	if p.State != VMUsageKnown || p.MemoryBytes != nil || p.CPUPercent == nil {
		t.Errorf("%+v", p)
	}
}

// Readings of a version that did not write down when the counts are from: the memory is known, the rest is not.
func TestVMUsageWithoutATime(t *testing.T) {
	readings := usage(0, "0444")
	readings[0].Sample.CountedAt, readings[1].Sample.CountedAt = nil, nil
	if got := drawn(t, VMUsagePoints(readings, usageStart, usageStart.Add(3*time.Minute), time.Minute)); got != "mm4" {
		t.Errorf("got %q", got)
	}
}
