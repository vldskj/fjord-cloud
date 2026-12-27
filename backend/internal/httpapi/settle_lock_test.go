package httpapi

import (
	"context"
	"testing"
	"time"
)

// What one project's look settles does not stand for another project's volume or VM of the same ID.
func TestLooksOfTwoProjectsSettleTheirOwn(t *testing.T) {
	locks, hold := &vpcLocks{}, make(chan struct{})
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	settle(short, locks, volumeLock("mine", "data"), func(context.Context) (bool, error) { <-hold; return false, nil })
	defer close(hold)
	wait, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	settled := false
	if !settle(wait, locks, volumeLock("theirs", "data"), func(context.Context) (bool, error) { settled = true; return true, nil }) || !settled {
		t.Error("theirs waited for mine")
	}
}
