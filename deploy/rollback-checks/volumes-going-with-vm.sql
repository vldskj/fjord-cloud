-- Volumes the delete under way of a VM was asked to take with it. An API without that keeps them: once the VM is gone
-- they are detached and stay until somebody deletes them, so tell the owners or delete them by hand after the rollback.
SELECT v.id, v.name, v.project_id, v.vm_id FROM volumes v
JOIN virtual_machines vm ON vm.id = v.vm_id
WHERE vm.status = 'Deleting' AND v.going_with_vm = vm.delete_token;
