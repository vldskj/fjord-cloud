package domain

import (
	"errors"
	"testing"
)

func TestNewProjectQuota(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	q, err := NewProjectQuota(map[QuotaResource]*int64{QuotaVMs: n(0), QuotaDiskBytes: n(5), QuotaCPUMillis: nil})
	if err != nil || len(q) != 2 || q[QuotaDiskBytes] != 5 {
		t.Errorf("%v %v", q, err)
	}
	for _, bad := range []map[QuotaResource]*int64{{"vm": n(1)}, {"vm": nil}, {QuotaVMs: n(-1)}, {QuotaVMs: n(maxQuota + 1)}} {
		if _, err := NewProjectQuota(bad); !errors.Is(err, ErrInvalidQuota) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}
