package domain

import "time"

// States of a VMMove. The last three are its end.
const (
	VMMoveWaiting  = "Waiting" // not asked of the cluster yet
	VMMoveMoving   = "Moving"
	VMMoveDone     = "Done"
	VMMoveFailed   = "Failed"
	VMMoveCanceled = "Canceled"
)

// Why a VMMove did not get its VM to another host.
const (
	VMMoveNoRoom     = "NO_ROOM"     // no host could take it
	VMMoveStopped    = "VM_STOPPED"  // it was stopped, restarted or deleted meanwhile
	VMMoveNotMovable = "NOT_MOVABLE" // the cluster cannot move it while it runs
	VMMoveOverdue    = "NOT_STARTED" // it was not begun in time, as when the API was gone
	VMMoveBroken     = "MOVE_FAILED"
	VMMoveByAdmin    = "CANCELED"
)

// VMMoveNoRoomAfter is how long a VM waits for room on another host before its move is given up.
const VMMoveNoRoomAfter = time.Minute

// VMMoveOverdueAfter is how old a move may be when it is begun. After a rollback to an API that knows no moves, one from
// days before must not begin by itself.
const VMMoveOverdueAfter = 10 * time.Minute

// VMMove is one move of a running VM to another host. The VM keeps running where it was until it is there, unless
// Restarts: then it is turned off and started there.
type VMMove struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"projectId"`
	VMID        string    `json:"vmId"`
	VMName      string    `json:"vmName"`
	VMCreatedAt time.Time `json:"vmCreatedAt"` // tells it from a later VM of the same ID
	FromHost    string    `json:"fromHost"`
	ChosenHost  string    `json:"chosenHost"` // empty for any
	Restarts    bool      `json:"restarts"`
	ToHost      string    `json:"toHost"` // where it went
	State       string    `json:"state"`
	Reason      string    `json:"reason"`
	Detail      string    `json:"detail"` // in the cluster's words
	RequestedBy string    `json:"requestedBy"`
	CreatedAt   time.Time `json:"createdAt"`
	// EndedAt is when it ended, nil while it goes on.
	EndedAt *time.Time `json:"endedAt"`
	// Stopping is the reason it is being given up for, while the cluster has not done so yet.
	Stopping string `json:"stopping"`
	// StepAt is when State became what it is, and SeenAt when the API last looked after the move.
	StepAt time.Time `json:"-"`
	SeenAt time.Time `json:"-"`
	// MemoryBytes is what the VM needs where it goes.
	MemoryBytes int64 `json:"-"`
}

// VMMoveLook is what the cluster has of a move.
type VMMoveLook struct {
	Asked       bool // the cluster was asked for the move and still has it
	Succeeded   bool
	Failed      bool
	Detail      string    // why it failed
	NoRoomSince time.Time // when the cluster found no host for the VM; zero when it has not
	Running     bool      // the VM runs
	Host        string    // where
	Movable     bool      // it can move while it runs
	NotMovable  string    // why it cannot
	// DisksChanging is set while a disk is being attached to the running VM or detached from it.
	DisksChanging bool
}

// VMMoveStep is what to do next about a move: ask the cluster for it, take that back, or write its State down.
type VMMoveStep struct {
	Ask, TakeBack bool
	State         string
	Reason        string
	Detail        string
	ToHost        string
	Stopping      string
}

// Next is the step that follows from what the cluster has.
func (m VMMove) Next(look VMMoveLook, now time.Time) VMMoveStep {
	end := func(reason, detail string) VMMoveStep {
		if reason == VMMoveByAdmin {
			return VMMoveStep{State: VMMoveCanceled, Reason: reason}
		}
		return VMMoveStep{State: VMMoveFailed, Reason: reason, Detail: detail}
	}
	notThere := func(detail string) VMMoveStep {
		switch {
		case m.Stopping != "":
			return end(m.Stopping, "")
		case !look.Running:
			return end(VMMoveStopped, "")
		}
		return end(VMMoveBroken, detail)
	}
	if !look.Asked {
		switch {
		case m.State == VMMoveMoving && look.Running && look.Host != m.FromHost:
			// Taken back too late, or cleared away after it was done.
			return VMMoveStep{State: VMMoveDone, ToHost: look.Host}
		case m.State == VMMoveMoving || m.Stopping != "":
			return notThere("the cluster no longer has the move")
		case !look.Running || look.Host != m.FromHost:
			return end(VMMoveStopped, "")
		case !look.Movable:
			return end(VMMoveNotMovable, look.NotMovable)
		case now.Sub(m.CreatedAt) > VMMoveOverdueAfter:
			return end(VMMoveOverdue, m.Detail) // why the cluster refused, if it did
		}
		return VMMoveStep{Ask: true, State: VMMoveMoving}
	}
	switch {
	case look.Succeeded:
		return VMMoveStep{State: VMMoveDone, ToHost: look.Host}
	case look.Failed:
		return notThere(look.Detail)
	case m.Stopping != "":
		return VMMoveStep{TakeBack: true, State: VMMoveMoving, Stopping: m.Stopping}
	case !look.NoRoomSince.IsZero() && now.Sub(look.NoRoomSince) >= VMMoveNoRoomAfter:
		return VMMoveStep{TakeBack: true, State: VMMoveMoving, Stopping: VMMoveNoRoom}
	}
	return VMMoveStep{State: VMMoveMoving}
}
