-- Rows here exist only on the version that keeps a deleted VM until the cluster has let it go: a version without
-- that has no loop to finish them, so the rows would keep their name, private address and subnet for good.
SELECT id, project_id, name, subnet_id FROM virtual_machines
WHERE status = 'Deleting';
