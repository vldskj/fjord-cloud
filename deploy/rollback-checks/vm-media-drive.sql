-- VMs whose own CD-ROM drive has held an ISO. A version without the drive does not know the copies of those ISOs: it
-- leaves them in the cluster when such a VM is deleted, and the screen shows no ISO in the drive. Take the ISOs out
-- and let the copies go first, or delete the copies (<vm id>-cdrom-media-<n>) by hand after the rollback.
SELECT id, name, project_id, media_image_id, media_generation, media_newest FROM virtual_machines
WHERE media_newest > 0;
