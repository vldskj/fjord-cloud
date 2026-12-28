package domain

import (
	"testing"
	"time"
)

func TestVMMoveNext(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	waiting := VMMove{FromHost: "a", State: VMMoveWaiting, CreatedAt: now.Add(-VMMoveOverdueAfter)}
	moving := VMMove{FromHost: "a", State: VMMoveMoving, CreatedAt: now.Add(-24 * time.Hour)}
	old := waiting
	old.CreatedAt = now.Add(-VMMoveOverdueAfter - time.Second)
	refused := old
	refused.Detail = "in-flight migration detected"
	with := func(m VMMove, stopping string) VMMove { m.Stopping = stopping; return m }
	onA := VMMoveLook{Running: true, Host: "a", Movable: true}
	asked := func(change func(*VMMoveLook)) VMMoveLook {
		look := onA
		look.Asked = true
		change(&look)
		return look
	}
	for _, tc := range []struct {
		name string
		move VMMove
		look VMMoveLook
		want VMMoveStep
	}{
		{"asks", waiting, onA, VMMoveStep{Ask: true, State: VMMoveMoving}},
		{"asked, but not written down", waiting, asked(func(*VMMoveLook) {}), VMMoveStep{State: VMMoveMoving}},
		{"not begun in time", old, onA, VMMoveStep{State: VMMoveFailed, Reason: VMMoveOverdue}},
		{"refused until too late", refused, onA, VMMoveStep{State: VMMoveFailed, Reason: VMMoveOverdue, Detail: "in-flight migration detected"}},
		{"asked in time, but not written down", old, asked(func(*VMMoveLook) {}), VMMoveStep{State: VMMoveMoving}},
		{"stopped before it was asked", waiting, VMMoveLook{}, VMMoveStep{State: VMMoveFailed, Reason: VMMoveStopped}},
		{"restarted elsewhere before it was asked", waiting, VMMoveLook{Running: true, Host: "b", Movable: true}, VMMoveStep{State: VMMoveFailed, Reason: VMMoveStopped}},
		{"cannot move", waiting, VMMoveLook{Running: true, Host: "a", NotMovable: "disk"}, VMMoveStep{State: VMMoveFailed, Reason: VMMoveNotMovable, Detail: "disk"}},
		{"canceled before it was asked", with(waiting, VMMoveByAdmin), onA, VMMoveStep{State: VMMoveCanceled, Reason: VMMoveByAdmin}},
		{"no room, not for long", moving, asked(func(l *VMMoveLook) { l.NoRoomSince = now.Add(-59 * time.Second) }), VMMoveStep{State: VMMoveMoving}},
		{"no room", moving, asked(func(l *VMMoveLook) { l.NoRoomSince = now.Add(-time.Minute) }), VMMoveStep{TakeBack: true, State: VMMoveMoving, Stopping: VMMoveNoRoom}},
		{"taken back for no room", with(moving, VMMoveNoRoom), onA, VMMoveStep{State: VMMoveFailed, Reason: VMMoveNoRoom}},
		{"canceled", with(moving, VMMoveByAdmin), asked(func(*VMMoveLook) {}), VMMoveStep{TakeBack: true, State: VMMoveMoving, Stopping: VMMoveByAdmin}},
		{"failed as it was canceled", with(moving, VMMoveByAdmin), asked(func(l *VMMoveLook) { l.Failed = true }), VMMoveStep{State: VMMoveCanceled, Reason: VMMoveByAdmin}},
		{"canceled too late", with(moving, VMMoveByAdmin), asked(func(l *VMMoveLook) { l.Succeeded, l.Host = true, "b" }), VMMoveStep{State: VMMoveDone, ToHost: "b"}},
		{"canceled too late, and cleared away", with(moving, VMMoveByAdmin), VMMoveLook{Running: true, Host: "b"}, VMMoveStep{State: VMMoveDone, ToHost: "b"}},
		{"done", moving, asked(func(l *VMMoveLook) { l.Succeeded, l.Host = true, "b" }), VMMoveStep{State: VMMoveDone, ToHost: "b"}},
		{"failed", moving, asked(func(l *VMMoveLook) { l.Failed, l.Detail = true, "slow" }), VMMoveStep{State: VMMoveFailed, Reason: VMMoveBroken, Detail: "slow"}},
		{"stopped on the way", moving, VMMoveLook{Asked: true, Failed: true, Detail: "shutdown"}, VMMoveStep{State: VMMoveFailed, Reason: VMMoveStopped}},
		{"somebody deleted it", moving, onA, VMMoveStep{State: VMMoveFailed, Reason: VMMoveBroken, Detail: "the cluster no longer has the move"}},
	} {
		if got := tc.move.Next(tc.look, now); got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}
