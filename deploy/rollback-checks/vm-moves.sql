-- Moves of VMs to other hosts that have not ended. A version without moves has no loop to finish them or to give them
-- up, and leaves a VM off that a move has turned off. Those that ended are only a record.
-- A move that is cut short may also leave the VM tied to hosts, which an older version does not undo; see
-- FJORD_VM_MOVES in the README. One that ended has left nothing on its VM.
SELECT id, vm_id, from_host, chosen_host, state FROM vm_moves
WHERE ended_at IS NULL;
