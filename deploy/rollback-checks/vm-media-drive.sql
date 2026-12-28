-- VMs whose own CD-ROM drive has an ISO in it, or may still have a copy of one in the cluster. A version without the
-- drive does not know those copies: it leaves them in the cluster when such a VM is deleted, and the screen shows no
-- ISO in the drive. Take the ISOs out and open each VM's page once, which removes the old copies and records it, or
-- delete the copies (<vm id>-cdrom-media-<n>) by hand after the rollback. Numbers in media_left are disks that were
-- in the way of a copy: they are not the VM's.
SELECT id, name, project_id, media_image_id, media_generation, media_newest, media_cleared, media_left FROM virtual_machines
WHERE media_image_id IS NOT NULL OR media_newest > media_cleared;
