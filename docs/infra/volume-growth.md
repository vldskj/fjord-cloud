# Growing volumes and root disks

A volume, or a VM's root disk, grows by asking its disk's claim (PVC) for more. Kubernetes lets a claim grow only when its StorageClass
says `allowVolumeExpansion: true`. The API reads that from the StorageClass named by `FJORD_KUBEVIRT_STORAGE_CLASS`.
`/api/v1/health` reports the result as `volumeGrowth`. The console offers to grow volumes and root disks only when it
is true.
With the setting off, nothing changes: growing is refused with `409 VOLUME_GROWTH_UNAVAILABLE`.

## Turning it on

The deploy files do not change StorageClasses. An administrator turns it on, once per cluster:

```sh
kubectl patch storageclass <name> -p '{"allowVolumeExpansion": true}'
```

`allowVolumeExpansion` may be changed after the class is made: Kubernetes keeps only the parameters, provisioner,
reclaim policy and binding mode as they were. The StorageClass needs a CSI driver with a resizer. csi-driver-nfs has one: its `csi-resizer` container.

## What happens

1. The API records the larger size within the project's disk limit, in one transaction.
2. It patches the claim's `spec.resources.requests.storage` and nothing else. It asks for the size the same way
   CDI asked when it made the disk. For a volume that adds the file-system overhead from `CDIConfig`. A root disk
   asks for the size alone, as it was made. It never asks for less than the claim has.
3. A request that fails, or that never went out because the API stopped, is sent again by a loop every 30 seconds.
   Each claim gets 10 seconds, so one the cluster does not answer holds up no other, and each round begins one claim
   further on, so such claims take turns in front. Volumes and root disks each have half of the round's 30 seconds,
   so volumes the cluster does not answer for do not keep root disks from their turn. Just before a claim is asked, the volume or VM is read from the
   database again; one that cannot be read is an error, and only one that is gone is left. The patch carries the
   claim's uid, so a claim made again under the same name is refused by the cluster, and its resourceVersion, so a
   late patch does not land on a claim asked for more since; that conflict is left for the next round. A claim that
   changes under its grow three rounds in a row is a failure of that round, logged as
   `the claim changed before each of the last 3 grows`; the count starts again once the claim grows, needs no more,
   or is not there for a round.
4. The volume or root disk shows as growing until the claim has been given its size. What the cluster says against it (a
   `ControllerResizeError` or `NodeResizeError` condition) is shown with it.
5. KubeVirt grows the disk image:
   - for a running VM, at once, through libvirt;
   - for a stopped VM, when it starts.

## What it does not do

- **NFS space.** An NFS claim's size is only a number. KubeVirt grows a disk image no further than the NFS server
  has free space, and says nothing to the API when it falls short. The size the guest sees cannot be read from the
  cluster. Check it in the guest with `lsblk`.
- **The file system in the guest** is not grown by the API. For a volume formatted at first boot (ext4), run
  `sudo resize2fs <device>` in the guest. On a root disk, images with cloud-init's default modules grow the root
  partition and its file system at every boot (`growpart`, then `resizefs`), so a restart is enough; other images
  need `growpart` and `resize2fs` by hand.
- **A root disk being made or reverted** cannot grow until it is done.
- **Snapshots** keep the size they were taken at. Reverting to one gives the disk its size now, not then.
- **Shrinking.** A disk never shrinks: the API refuses it, and Kubernetes refuses it as well.
- **What the claim says on NFS.** csi-driver-nfs answers every resize with the size it was asked for and checks no
  space ([csi-driver-nfs@d2aaf7c (v4.13.3) `pkg/nfs/controllerserver.go:470-483`](https://github.com/kubernetes-csi/csi-driver-nfs/blob/d2aaf7c/pkg/nfs/controllerserver.go#L470-L483)).
  The claim's capacity, and so the console, shows the new size even when the disk image grew less.
- **A larger file-system overhead grows volumes nobody grew.** The loop asks a volume's claim for its size plus the
  overhead `CDIConfig` gives now. If that overhead is raised, every volume's claim asks for less than that, and the
  loop grows all of them a little, also those nobody asked to grow. A claim never shrinks, so lowering the overhead
  again does not undo it. Change the overhead only with growing turned off, or accept that.
- **When the class cannot be read**, the API does not say that the storage does not let disks grow: a grow is refused
  with 503 `VOLUME_GROWTH_UNKNOWN`, to be tried again, and a growing disk shows no reason.
- **Turned off after growing.** Where the storage class no longer lets disks grow, a disk the database grew and the
  cluster did not still shows as growing, with the reason, and the loop asks for nothing.

## A database older than the disks

After a restore of an older database, a disk can be larger than the database says. Nothing changes the database by
itself:

- The loop logs it once per disk: `grow disks: volume <id> asks for <n> bytes, more than the database says`.
- Growing such a disk to a size it already has is refused with `VOLUME_DISK_LARGER` or `ROOT_DISK_LARGER`, which
  says how large the disk is. Ask for more than that, or set the size in the database by hand
  (`volumes.size_bytes`, `virtual_machines.root_disk_bytes`) to what the message says, after checking the quota.

See also [disks the database does not know](disks-the-database-does-not-know.md).
