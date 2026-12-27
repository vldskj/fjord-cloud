-- Rows here exist only on the version with backups: volumes still being filled from a backup, or whose filling
-- failed. An older version would let them be attached with a blank or half-written disk. The backups table itself
-- is noticed as a new table.
SELECT 'volume' AS kind, id FROM volumes WHERE restore_state <> '';
