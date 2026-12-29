-- Rows here exist only on the version with backups: volumes and virtual machines still being made from a backup, or
-- whose filling failed or is held, and backups of virtual machines not yet copied. An older version would let such a
-- volume be attached, or such a VM be started, with a blank or half-written disk, and would start or delete a VM whose
-- backup is waiting or being copied. The backups table itself is noticed as a new table.
SELECT 'volume' AS kind, id FROM volumes WHERE restore_state <> ''
UNION ALL
SELECT 'virtual machine', id FROM virtual_machines WHERE restore_state <> ''
UNION ALL
SELECT 'virtual machine backup', id FROM backups WHERE kind = 'vm' AND status IN ('Queued', 'Running', 'Cancelling');
