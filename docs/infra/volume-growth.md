# Growing volumes and root disks

A volume, or a VM's root disk, grows by asking its disk's claim (PVC) for more. Kubernetes lets a claim grow only when its StorageClass
says `allowVolumeExpansion: true`. The API reads that from the StorageClass named by `FJORD_STORAGE_CLASS`.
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
