package domain

import (
	"testing"
	"time"
)

func TestVMMoveNextRestart(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	in := func(state, stopping string) VMMove {
		return VMMove{FromHost: "a", Restarts: true, State: state, Stopping: stopping, StepAt: now.Add(-time.Minute), SeenAt: now}
	}
	left := func(m VMMove) VMMove { m.SeenAt = now.Add(-VMMoveOverdueAfter - time.Second); return m }
	late := func(m VMMove) VMMove { m.StepAt = now.Add(-VMMoveStartWithin); return m }
	toB := func(m VMMove) VMMove { m.ChosenHost = "b"; return m }
	runs := func(host string) VMRestartLook {
		return VMRestartLook{Exists: true, Instance: true, Running: true, Host: host}
	}
	tied := func(l VMRestartLook) VMRestartLook { l.Tied = true; return l }
	off := VMRestartLook{Exists: true, Halted: true, ByMove: true, Since: true}
	stops := VMRestartLook{Exists: true, Halted: true, ByMove: true, Since: true, Instance: true, Host: "a"}
	changed := VMRestartLook{Exists: true, Halted: true, ByMove: true} // and off again
	byUser := VMRestartLook{Exists: true, Halted: true}
	waits := VMRestartLook{Exists: true, Instance: true, Tied: true}
	step := func(act, state, stopping string) VMRestartStep {
		return VMRestartStep{Act: act, VMMoveStep: VMMoveStep{State: state, Stopping: stopping}}
	}
	end := func(act, state, reason, host string) VMRestartStep {
		return VMRestartStep{Act: act, VMMoveStep: VMMoveStep{State: state, Reason: reason, ToHost: host}}
	}
	for _, tc := range []struct {
		name string
		move VMMove
		look VMRestartLook
		want VMRestartStep
	}{
		{"begins", in(VMMoveWaiting, ""), runs("a"), step(VMMoveHalt, VMMoveStopping, "")},
		{"canceled before it began", in(VMMoveWaiting, VMMoveByAdmin), runs("a"), end("", VMMoveCanceled, VMMoveByAdmin, "")},
		{"stopped before it began", in(VMMoveWaiting, ""), off, end("", VMMoveFailed, VMMoveStopped, "")},
		{"left before it began", left(in(VMMoveWaiting, "")), runs("a"), end("", VMMoveFailed, VMMoveOverdue, "")},

		{"written down, but not turned off", in(VMMoveStopping, ""), runs("a"), step(VMMoveHalt, VMMoveStopping, "")},
		{"canceled before it was turned off", in(VMMoveStopping, VMMoveByAdmin), runs("a"), end("", VMMoveCanceled, VMMoveByAdmin, "")},
		{"goes off, however long that takes", late(in(VMMoveStopping, "")), stops, step("", VMMoveStopping, "")},
		{"canceled as it goes off", in(VMMoveStopping, VMMoveByAdmin), stops, step("", VMMoveStopping, "")},
		{"is off", in(VMMoveStopping, ""), off, step(VMMoveStartThere, VMMoveStarting, "")},
		{"is off, and canceled", in(VMMoveStopping, VMMoveByAdmin), off, step("", VMMoveReturning, VMMoveByAdmin)},
		{"left while off", left(in(VMMoveStopping, "")), off, step("", VMMoveReturning, VMMoveOverdue)},
		{"left, and turned on by its user", left(in(VMMoveStopping, "")), runs("a"), end("", VMMoveFailed, VMMoveOverdue, "")},

		{"written down, but not started", in(VMMoveStarting, ""), off, step(VMMoveStartThere, VMMoveStarting, "")},
		{"starts", in(VMMoveStarting, ""), waits, step("", VMMoveStarting, "")},
		{"is there", in(VMMoveStarting, ""), tied(runs("b")), end(VMMoveFree, VMMoveDone, "", "b")},
		{"is there, and canceled too late", in(VMMoveStarting, VMMoveByAdmin), tied(runs("b")), end(VMMoveFree, VMMoveDone, "", "b")},
		{"is not on the chosen host", toB(in(VMMoveStarting, "")), runs("c"), end("", VMMoveFailed, VMMoveNotStartedThere, "c")},
		{"does not start in time", late(in(VMMoveStarting, "")), waits, step("", VMMoveReturning, VMMoveNotStartedThere)},
		{"canceled as it starts", in(VMMoveStarting, VMMoveByAdmin), waits, step("", VMMoveReturning, VMMoveByAdmin)},
		{"left as it starts", left(in(VMMoveStarting, "")), waits, step("", VMMoveReturning, VMMoveOverdue)},

		{"goes back", in(VMMoveReturning, VMMoveNotStartedThere), waits, step(VMMoveHalt, VMMoveReturning, "")},
		{"goes back, and is still there", in(VMMoveReturning, VMMoveNotStartedThere), stops, step("", VMMoveReturning, "")},
		{"goes back, and is off", in(VMMoveReturning, VMMoveNotStartedThere), off, step(VMMoveStartAnywhere, VMMoveReturning, "")},
		{"goes back, and starts", in(VMMoveReturning, VMMoveNotStartedThere), VMRestartLook{Exists: true, Instance: true}, step("", VMMoveReturning, "")},
		{"goes back, and does not start", late(in(VMMoveReturning, VMMoveNotStartedThere)), VMRestartLook{Exists: true, Instance: true}, end("", VMMoveFailed, VMMoveNotOnAgain, "")},
		{"goes back, and has no instance", late(in(VMMoveReturning, VMMoveNotStartedThere)), VMRestartLook{Exists: true}, end("", VMMoveFailed, VMMoveNotOnAgain, "")},
		{"goes back after a cancel, and does not start", late(in(VMMoveReturning, VMMoveByAdmin)), VMRestartLook{Exists: true, Instance: true}, end("", VMMoveFailed, VMMoveNotOnAgain, "")},
		{"goes back late, and is still tied", late(in(VMMoveReturning, VMMoveNotStartedThere)), waits, step(VMMoveHalt, VMMoveReturning, "")},
		{"goes back late, and goes off", late(in(VMMoveReturning, VMMoveNotStartedThere)), stops, step("", VMMoveReturning, "")},
		{"goes back late, and is off", late(in(VMMoveReturning, VMMoveNotStartedThere)), off, step(VMMoveStartAnywhere, VMMoveReturning, "")},
		{"is back", in(VMMoveReturning, VMMoveNotStartedThere), runs("a"), end("", VMMoveFailed, VMMoveNotStartedThere, "")},
		{"is back after a cancel, on another host", in(VMMoveReturning, VMMoveByAdmin), runs("b"), end("", VMMoveCanceled, VMMoveByAdmin, "b")},
		{"got there after all", in(VMMoveReturning, VMMoveNotStartedThere), tied(runs("b")), end(VMMoveFree, VMMoveDone, "", "b")},

		// Off, and not known to be so by the move alone: it is not turned on.
		{"left while off, and changed since", left(in(VMMoveStopping, "")), changed, end("", VMMoveFailed, VMMoveLeftOff, "")},
		{"left before the start, and changed since", left(in(VMMoveStarting, "")), changed, end("", VMMoveFailed, VMMoveLeftOff, "")},
		{"left there, and turned off since", left(in(VMMoveStarting, "")), tied(byUser), end(VMMoveFree, VMMoveFailed, VMMoveLeftOff, "")},
		{"left as it went back, and changed since", left(in(VMMoveReturning, VMMoveByAdmin)), changed, end("", VMMoveFailed, VMMoveLeftOff, "")},
		{"left as it went back, and turned off since", left(in(VMMoveReturning, VMMoveNotStartedThere)), byUser, end("", VMMoveFailed, VMMoveLeftOff, "")},
		{"left as it went back, and not touched", left(in(VMMoveReturning, VMMoveNotStartedThere)), off, step(VMMoveStartAnywhere, VMMoveReturning, "")},
		{"written down, and turned off by its user first", in(VMMoveStopping, ""), byUser, end("", VMMoveFailed, VMMoveStopped, "")},
		{"turned off by somebody as it starts", in(VMMoveStarting, ""), tied(byUser), end(VMMoveFree, VMMoveFailed, VMMoveStopped, "")},
		{"changed as it is off, but looked after", in(VMMoveStopping, ""), changed, step(VMMoveStartThere, VMMoveStarting, "")},
	} {
		if got := tc.move.NextRestart(tc.look, now); got != tc.want {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
	// Whatever goes on, a user who stops the VM has it stay off, and one that is gone needs nothing.
	for _, state := range []string{VMMoveWaiting, VMMoveStopping, VMMoveStarting, VMMoveReturning} {
		if got, want := in(state, VMMoveStopped).NextRestart(tied(stops), now), end(VMMoveFree, VMMoveFailed, VMMoveStopped, ""); got != want {
			t.Errorf("%s, stopped by its user:\n got %+v\nwant %+v", state, got, want)
		}
		if got, want := in(state, "").NextRestart(VMRestartLook{}, now), end("", VMMoveFailed, VMMoveStopped, ""); got != want {
			t.Errorf("%s, gone:\n got %+v\nwant %+v", state, got, want)
		}
	}
}
