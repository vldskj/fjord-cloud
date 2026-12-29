package domain

import (
	"testing"
	"time"
)

func TestStorageStateNow(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	full := func(used int64, ago time.Duration) *StorageUsage {
		return &StorageUsage{At: now.Add(-ago), UsedBytes: used, TotalBytes: 1000}
	}
	silent := func(times int, ago time.Duration) StorageSilence {
		return StorageSilence{Times: times, First: now.Add(-time.Hour), Last: now.Add(-ago)}
	}
	for name, test := range map[string]struct {
		usage   *StorageUsage
		silence StorageSilence
		want    StorageState
	}{
		"room":                    {full(799, 0), StorageSilence{}, StorageOK},
		"80%":                     {full(800, 0), StorageSilence{}, StorageLow},
		"just under 90%":          {full(899, 0), StorageSilence{}, StorageLow},
		"90%":                     {full(900, 0), StorageSilence{}, StorageVeryLow},
		"15 minutes old":          {full(1, 15*time.Minute), StorageSilence{}, StorageOK},
		"older":                   {full(1, 15*time.Minute+1), StorageSilence{}, StorageUnknown},
		"never read":              {nil, StorageSilence{}, StorageUnknown},
		"no size":                 {&StorageUsage{At: now}, StorageSilence{}, StorageUnknown},
		"missed once":             {full(1, 0), silent(1, 0), StorageOK},
		"missed twice":            {full(950, 0), silent(2, 0), StorageNoAnswer},
		"missed, never read":      {nil, silent(2, 0), StorageNoAnswer},
		"nobody asks any more":    {full(1, 0), silent(9, 3*time.Minute), StorageOK},
		"nobody asks, nothing in": {nil, silent(9, 3*time.Minute), StorageUnknown},
	} {
		state, since := StorageStateNow(test.usage, test.silence, now)
		if state != test.want || (since != nil) != (test.want == StorageNoAnswer) {
			t.Errorf("%s: %s since %v, want %s", name, state, since, test.want)
		}
		if since != nil && !since.Equal(now.Add(-time.Hour)) {
			t.Errorf("%s: since %v", name, since)
		}
	}
}

func TestStorageUsagePoints(t *testing.T) {
	from := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	minute := func(n int) time.Time { return from.Add(time.Duration(n) * time.Minute) }
	var usage []StorageUsage
	var answers []StorageAnswer
	for n := range 31 {
		if n <= 20 { // the driver goes on for a while after the server is gone at 10
			usage = append(usage, StorageUsage{At: minute(n), UsedBytes: 100, TotalBytes: 1000})
		}
		answers = append(answers, StorageAnswer{At: minute(n), Answered: n < 10 || n >= 25})
	}
	var got string
	for _, p := range StorageUsagePoints(usage, answers, from, minute(30), 5*time.Minute) {
		got += string(p.State)
		if p.UsedBytes != nil {
			if *p.UsedBytes != 100 {
				t.Errorf("%v", *p.UsedBytes)
			}
			got += "+"
		}
		got += " "
	}
	if want := "ok+ ok+ off off off unread "; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// Storage that nobody can ask still has its usage.
	if p := StorageUsagePoints(usage, nil, from, minute(5), 5*time.Minute); len(p) != 1 || p[0].State != VMUsageKnown {
		t.Errorf("%+v", p)
	}
}
