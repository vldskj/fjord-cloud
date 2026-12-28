# Disks the database does not know

> **Warning: after the database was restored from an older backup, do not delete these disks.** One of them can be
> the disk a VM really uses, holding everything written since the backup. Ask the owner of the volume or VM first.

## Clearing a revert disk that was never finished

A revert can leave its new disk half made, for example when the API was killed before the database recorded it. Every
revert of that volume or VM is then refused with `409 REVERT_DISK_IN_THE_WAY`. When the database was **not** restored
from a backup, clear it in this order:

1. Find the disk's name in the API's log: `kubectl -n fjord-system logs deploy/fjord-api | grep 'disks: '`.
2. Check that no VM and no VM instance uses its claim (the commands in step 3 of [Find out what the disk is](#find-out-what-the-disk-is)).
3. Check that its number is larger than the `disk_generation` (for a VM: `root_disk_generation`) and the
   `revert_disk` the database has (step 2 of [Find out what the disk is](#find-out-what-the-disk-is)).
4. Delete its DataVolume and its claim (see [When it may be deleted](#when-it-may-be-deleted)).

The revert can then be started again.

## Disks larger than the database says

A restored database can also be older than a disk it knows: the disk was grown after the backup. The API leaves the
size as the database has it, and logs once that the disk asks for more. See
[growing volumes and root disks](volume-growth.md#a-database-older-than-the-disks).

## Background

Fjord Cloud never deletes a disk the database does not know. This happens after the database is restored from a
backup that is older than the disks, or when a revert's new disk was made but the answer never came back. A person
decides what to do with such disks. This page says how.

Disks live in the namespace `fjord-vms`:

- A volume's disks are named `<volume ID>-volume` (disk 0) and `<volume ID>-volume-r<n>`.
- A VM's root disks are named `<VM ID>-rootdisk` and `<VM ID>-rootdisk-r<n>`.
- Each disk is a DataVolume and a PersistentVolumeClaim of the same name. CDI may already have removed the DataVolume
  and left the claim.

## Where they show up

The API logs two kinds of line:

- `disks: DataVolume <name>, made <time>, from snapshot <snapshot>: is in the cluster already, ...`
  A revert of a volume or VM was refused with `409 REVERT_DISK_IN_THE_WAY`. The disk with the next number is
  already there. Every revert of that volume or VM is refused the same way until the disk is gone.
- `disks: deleting volume <ID> leaves ..., which the database does not know; ...`
  A volume or VM was deleted. The disks named were numbered past what the database knows, and were left.

Read the logs with `kubectl -n fjord-system logs deploy/fjord-api | grep 'disks: '`.

## Find out what the disk is

1. Look at it:

   ```sh
   kubectl -n fjord-vms get datavolume,pvc <name> -o yaml
   ```

   - `metadata.creationTimestamp` is when it was made.
   - `spec.source.snapshot.name` (on the DataVolume) is the snapshot it was made from: `<snapshot ID>-snapshot`.
   - `metadata.annotations["fjord-cloud.io/volume-id"]` or `["fjord-cloud.io/vm-id"]` is whose disk it is.

2. Compare with what the database knows:

   ```sh
   kubectl -n fjord-system exec -i deploy/fjord-postgres -- psql -U fjord -d fjord -c \
     "SELECT id, disk_generation, revert_disk, reverting_to FROM volumes WHERE id = '<volume ID>'"
   kubectl -n fjord-system exec -i deploy/fjord-postgres -- psql -U fjord -d fjord -c \
     "SELECT id, root_disk_generation, revert_disk, reverting_to FROM virtual_machines WHERE id = '<VM ID>'"
   ```

   The database knows the disks numbered up to the larger of the current disk and `revert_disk`. A disk numbered
   past that was made after the backup the database came from, or by a revert whose answer never came back.

3. Check that nothing uses it. Each of these must print nothing:

   ```sh
   kubectl -n fjord-vms get vm -o json |
     jq -r '.items[] | select(.spec.template.spec.volumes[]?.persistentVolumeClaim.claimName == "<name>"
       or .spec.template.spec.volumes[]?.dataVolume.name == "<name>") | .metadata.name'
   kubectl -n fjord-vms get vmi -o json |
     jq -r '.items[] | select(.spec.volumes[]?.persistentVolumeClaim.claimName == "<name>"
       or .spec.volumes[]?.dataVolume.name == "<name>") | .metadata.name'
   kubectl -n fjord-vms get pods -o json |
     jq -r '.items[] | select(.spec.volumes[]?.persistentVolumeClaim.claimName == "<name>") | .metadata.name'
   ```

## When it may be deleted

Delete it only if all of these hold:

- No VM and no pod uses it (step 3).
- The database's current disk of that volume or VM is there: `<ID>-volume` or `<ID>-volume-r<current>`, or the
  root disk of that number.
- It holds nothing anyone wants. Either:
  - It was made by a revert that was refused or never answered. It was made from the snapshot being reverted to,
    around the time of that revert, and no VM ever used it, so it holds only the snapshot.
  - Or the volume's or VM's owner has said that what was written to it after the backup may go.

When in doubt, leave it, and ask the owner of the volume or VM. A disk that is left costs only storage.

To delete it:

```sh
kubectl -n fjord-vms delete datavolume <name> --ignore-not-found
kubectl -n fjord-vms delete pvc <name> --ignore-not-found
```

After that, a refused revert of that volume or VM can be started again.

## Keeping what is on it

If the owner wants what is on the disk, do not delete it. Keep it and say so to the owner. Fjord Cloud cannot yet
make a volume out of a disk it does not know. Moving the data onto a new volume is a manual task, done case by case.
