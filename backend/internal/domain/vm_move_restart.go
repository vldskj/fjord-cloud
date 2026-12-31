package domain

import "time"

// States of a VMMove that turns the VM off and on again, between VMMoveWaiting and its end.
const (
	VMMoveStopping  = "Stopping"  // it is being turned off, by the move
	VMMoveStarting  = "Starting"  // it is to start on another host
	VMMoveReturning = "Returning" // it could not start there, or need not any more: it is to start on any host
)

// VMMoveStartWithin is how long a VM may take to run on another host before it is started on any.
const VMMoveStartWithin = 3 * time.Minute

// VMMoveNotStartedThere is the Reason of a VM that did not start on another host.
const VMMoveNotStartedThere = "NOT_STARTED_THERE"

// VMMoveNotOnAgain is the Reason of a VM that was started on any host after its move was given up, and does not run.
const VMMoveNotOnAgain = "NOT_ON_AGAIN"

// VMMoveLeftOff is the Reason of a VM that is off when the API comes back to its move, where its user may have turned it
// off meanwhile. It is left so, for the admin to see.
const VMMoveLeftOff = "LEFT_OFF"

// What to have the cluster do about a VM that is moved by a restart. Each can be asked for again, and all but the second
// leave nothing on the VM that ties it to a host.
const (
	VMMoveHalt          = "halt"
	VMMoveStartThere    = "start there" // on the chosen host, or on any but the one it was on
	VMMoveStartAnywhere = "start anywhere"
	VMMoveFree          = "free" // no longer tied to a host, and otherwise left as it is
)

// VMRestartLook is what the cluster has of a VM that is moved by a restart.
type VMRestartLook struct {
	Exists   bool   // the VM is in the cluster
	Halted   bool   // it is not to run
	Instance bool   // it runs, starts or stops, or may yet start as the cluster has not taken in that it is Halted
	Running  bool   // it runs, and is to run on
	Host     string // where
	Tied     bool   // a move has tied it to a host
	ByMove   bool   // Halted by a move, though its user may have turned it on and off since
	Since    bool   // Halted by a move, and nothing of the VM was changed since
}

// VMRestartStep is what to do next. An end is written down after Act was done, and anything else before, so that a move
// is never thought to have done less than it has.
type VMRestartStep struct {
	Act string // empty for nothing
	VMMoveStep
}

// NextRestart is the step that follows for a move by a restart. As long as the VM's host answers, a VM that the move
// turned off is turned on again however the move goes, unless its user has stopped it. Whether it then runs is no longer the
// move's to wait for.
func (m VMMove) NextRestart(look VMRestartLook, now time.Time) VMRestartStep {
	to := func(state, act, stopping string) VMRestartStep {
		return VMRestartStep{Act: act, VMMoveStep: VMMoveStep{State: state, Stopping: stopping}}
	}
	end := func(state, reason, toHost string) VMRestartStep {
		step := VMRestartStep{VMMoveStep: VMMoveStep{State: state, Reason: reason, ToHost: toHost}}
		if look.Tied {
			step.Act = VMMoveFree
		}
		return step
	}
	givenUp := func(reason string) VMRestartStep {
		toHost := ""
		if look.Running && look.Host != m.FromHost {
			toHost = look.Host
		}
		if reason == VMMoveByAdmin {
			return end(VMMoveCanceled, reason, toHost)
		}
		return end(VMMoveFailed, reason, toHost)
	}
	arrived := look.Running && look.Host != m.FromHost && (m.ChosenHost == "" || look.Host == m.ChosenHost)
	// Nobody looked after it, as while an API ran that knows no moves. Its user may have used the VM since.
	left := now.Sub(m.SeenAt) > VMMoveOverdueAfter
	if !look.Exists || m.Stopping == VMMoveStopped {
		return givenUp(VMMoveStopped)
	}
	if look.Halted && m.State != VMMoveWaiting {
		if left && !look.Since {
			return end(VMMoveFailed, VMMoveLeftOff, "")
		}
		if !look.ByMove {
			return givenUp(VMMoveStopped)
		}
	}
	switch m.State {
	case VMMoveWaiting:
		switch {
		case m.Stopping != "":
			return givenUp(m.Stopping)
		case left:
			return givenUp(VMMoveOverdue)
		case !look.Running || look.Host != m.FromHost:
			return givenUp(VMMoveStopped)
		}
		return to(VMMoveStopping, VMMoveHalt, "")
	case VMMoveStopping:
		switch {
		case !look.Halted && (left || m.Stopping != ""):
			// Not turned off yet, or turned on by its user since.
			if left {
				return givenUp(VMMoveOverdue)
			}
			return givenUp(m.Stopping)
		case !look.Halted:
			return to(VMMoveStopping, VMMoveHalt, "")
		case left:
			return to(VMMoveReturning, "", VMMoveOverdue)
		case look.Instance:
			return to(VMMoveStopping, "", "")
		case m.Stopping != "":
			return to(VMMoveReturning, "", m.Stopping)
		}
		return to(VMMoveStarting, VMMoveStartThere, "")
	case VMMoveStarting:
		switch {
		case arrived:
			return end(VMMoveDone, "", look.Host)
		case look.Running:
			return givenUp(VMMoveNotStartedThere)
		case m.Stopping != "":
			return to(VMMoveReturning, "", m.Stopping)
		case left:
			return to(VMMoveReturning, "", VMMoveOverdue)
		case now.Sub(m.StepAt) >= VMMoveStartWithin:
			return to(VMMoveReturning, "", VMMoveNotStartedThere)
		case look.Halted:
			return to(VMMoveStarting, VMMoveStartThere, "")
		}
		return to(VMMoveStarting, "", "")
	}
	// VMMoveReturning
	switch {
	case arrived && look.Tied: // after all, before anything was undone
		return end(VMMoveDone, "", look.Host)
	case look.Running:
		return givenUp(m.Stopping)
	case look.Tied:
		return to(VMMoveReturning, VMMoveHalt, "") // what waits for a host keeps the tie it was made with
	case look.Halted && !look.Instance:
		return to(VMMoveReturning, VMMoveStartAnywhere, "")
	case !look.Halted && now.Sub(m.StepAt) >= VMMoveStartWithin:
		// It is to run, on any host, and does not: for want of room or of one of its disks. While the move goes on, nobody
		// can take that disk off.
		return end(VMMoveFailed, VMMoveNotOnAgain, "")
	}
	return to(VMMoveReturning, "", "")
}
