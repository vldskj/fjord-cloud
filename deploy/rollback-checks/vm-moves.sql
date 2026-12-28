-- Moves of VMs to other hosts that have not ended. A version without moves has no loop to finish them or to give them
-- up. Those that ended are only a record.
SELECT id, vm_id, from_host, chosen_host, state FROM vm_moves
WHERE ended_at IS NULL;
