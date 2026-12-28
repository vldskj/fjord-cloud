package store

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var ErrVMMoving = errors.New("the virtual machine is already being moved")

// A move goes with its VM's row. A VM has at most one that has not ended.
const vmMoveSchema = `
CREATE TABLE IF NOT EXISTS vm_moves (
  id text PRIMARY KEY,
  vm_id text NOT NULL REFERENCES virtual_machines(id) ON DELETE CASCADE,
  from_host text NOT NULL,
  chosen_host text NOT NULL DEFAULT '',
  to_host text NOT NULL DEFAULT '',
  state text NOT NULL,
  reason text NOT NULL DEFAULT '',
  detail text NOT NULL DEFAULT '',
  stopping text NOT NULL DEFAULT '',
  requested_by text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  ended_at timestamptz
);
ALTER TABLE vm_moves ADD COLUMN IF NOT EXISTS restarts boolean NOT NULL DEFAULT false;
ALTER TABLE vm_moves ADD COLUMN IF NOT EXISTS step_at timestamptz NOT NULL DEFAULT now(); -- when state became what it is
ALTER TABLE vm_moves ADD COLUMN IF NOT EXISTS seen_at timestamptz NOT NULL DEFAULT now(); -- when an API last looked after it
CREATE UNIQUE INDEX IF NOT EXISTS vm_moves_one_at_a_time ON vm_moves (vm_id) WHERE ended_at IS NULL;
`

const selectVMMoves = `SELECT m.id, v.project_id, m.vm_id, v.name, m.from_host, m.chosen_host, m.to_host, m.state, m.reason,
  m.detail, m.requested_by, m.created_at, m.ended_at, m.stopping,
  m.restarts, m.step_at, m.seen_at, v.memory_bytes, v.created_at
FROM vm_moves m JOIN virtual_machines v ON v.id = m.vm_id `

func scanVMMove(row pgx.CollectableRow) (domain.VMMove, error) {
	var m domain.VMMove
	err := row.Scan(&m.ID, &m.ProjectID, &m.VMID, &m.VMName, &m.FromHost, &m.ChosenHost, &m.ToHost, &m.State, &m.Reason,
		&m.Detail, &m.RequestedBy, &m.CreatedAt, &m.EndedAt, &m.Stopping,
		&m.Restarts, &m.StepAt, &m.SeenAt, &m.MemoryBytes, &m.VMCreatedAt)
	return m, err
}

func (p *Postgres) listVMMoves(ctx context.Context, where string, args ...any) ([]domain.VMMove, error) {
	rows, err := p.pool.Query(ctx, selectVMMoves+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanVMMove)
}

// StartVMMove records that vm is to go from one host to another, chosen or any, by a restart or as it runs. ErrNotFound
// is for one deleted or made anew meanwhile.
func (p *Postgres) StartVMMove(ctx context.Context, vm domain.VirtualMachine, fromHost, chosenHost string, restarts bool, requestedBy string) (domain.VMMove, error) {
	id := "move-" + strings.ToLower(rand.Text())
	tag, err := p.pool.Exec(ctx, `INSERT INTO vm_moves (id, vm_id, from_host, chosen_host, state, requested_by, restarts)
SELECT $1, id, $4, $5, $6, $7, $9 FROM virtual_machines WHERE id = $2 AND created_at = $3 AND status <> $8`,
		id, vm.ID, vm.CreatedAt, fromHost, chosenHost, domain.VMMoveWaiting, requestedBy, domain.VirtualMachineDeleting, restarts)
	if violatesUnique(err, "vm_moves_one_at_a_time") {
		return domain.VMMove{}, ErrVMMoving
	}
	if err != nil {
		return domain.VMMove{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.VMMove{}, ErrNotFound
	}
	return p.GetVMMove(ctx, id)
}

// GetVMMove reads one move, ended or not.
func (p *Postgres) GetVMMove(ctx context.Context, id string) (domain.VMMove, error) {
	moves, err := p.listVMMoves(ctx, `WHERE m.id = $1`, id)
	if err == nil && len(moves) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return domain.VMMove{}, err
	}
	return moves[0], nil
}

// ListUnendedVMMoves lists the moves that go on, oldest first.
func (p *Postgres) ListUnendedVMMoves(ctx context.Context) ([]domain.VMMove, error) {
	return p.listVMMoves(ctx, `WHERE m.ended_at IS NULL ORDER BY m.created_at, m.id`)
}

// ListVMMoves lists the moves that go on and those that ended since, newest first.
func (p *Postgres) ListVMMoves(ctx context.Context, since time.Time) ([]domain.VMMove, error) {
	return p.listVMMoves(ctx, `WHERE m.ended_at IS NULL OR m.ended_at >= $1 ORDER BY m.created_at DESC, m.id`, since)
}

// VMMoving says whether a VM is being moved, and whether by a restart.
func (p *Postgres) VMMoving(ctx context.Context, vmID string) (moving, restarts bool, err error) {
	err = p.pool.QueryRow(ctx, `SELECT count(*) > 0, coalesce(bool_or(restarts), false) FROM vm_moves WHERE vm_id = $1 AND ended_at IS NULL`,
		vmID).Scan(&moving, &restarts)
	return moving, restarts, err
}

// UserStopsVM has a move by a restart, if one goes on, leave the VM off, whatever it was given up for before.
func (p *Postgres) UserStopsVM(ctx context.Context, vmID string) error {
	_, err := p.pool.Exec(ctx, `UPDATE vm_moves SET stopping = $2 WHERE vm_id = $1 AND ended_at IS NULL AND restarts`, vmID, domain.VMMoveStopped)
	return err
}

// StopVMMove asks for a move that goes on to be given up, for a reason. The first reason stays. ErrNotFound is for one
// that has ended.
func (p *Postgres) StopVMMove(ctx context.Context, id, reason string) (domain.VMMove, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE vm_moves SET stopping = CASE WHEN stopping = '' THEN $2 ELSE stopping END
WHERE id = $1 AND ended_at IS NULL`, id, reason)
	if err != nil {
		return domain.VMMove{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.VMMove{}, ErrNotFound
	}
	return p.GetVMMove(ctx, id)
}

// StopVMMoveOf is StopVMMove for the move of a VM that goes on.
func (p *Postgres) StopVMMoveOf(ctx context.Context, vmID, reason string) (domain.VMMove, error) {
	moves, err := p.listVMMoves(ctx, `WHERE m.vm_id = $1 AND m.ended_at IS NULL`, vmID)
	if err == nil && len(moves) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return domain.VMMove{}, err
	}
	return p.StopVMMove(ctx, moves[0].ID, reason)
}

// RecordVMMove writes down where a move that goes on is, and that it was looked after. An end is final.
func (p *Postgres) RecordVMMove(ctx context.Context, id string, step domain.VMMoveStep) error {
	ended := step.State == domain.VMMoveDone || step.State == domain.VMMoveFailed || step.State == domain.VMMoveCanceled
	_, err := p.pool.Exec(ctx, `UPDATE vm_moves SET state = $2, reason = $3, detail = $4, to_host = $5,
  stopping = CASE WHEN stopping = '' THEN $7 ELSE stopping END,
  step_at = CASE WHEN state = $2 THEN step_at ELSE now() END, seen_at = now(),
  ended_at = CASE WHEN $6 THEN now() END
WHERE id = $1 AND ended_at IS NULL`, id, step.State, step.Reason, step.Detail, step.ToHost, ended, step.Stopping)
	return err
}
