# Kamaji for a dev cluster

Managed Kubernetes needs [Kamaji](https://github.com/clastix/kamaji), which runs the control planes of user
clusters, and cert-manager, which Kamaji needs. Both are installed by hand, and Flux does not manage them: the
data of every user cluster is in Kamaji's etcd, so a merge or a rollback must not touch it.

The API needs no restart when Kamaji is installed later: it looks for the TenantControlPlane CRD each time.

The feature is off until the API has `FJORD_KUBERNETES_VERSIONS`, such as `v1.37.0,v1.36.0`; changing it needs a
restart. This Kamaji runs versions up to v1.37. `FJORD_KUBERNETES_MAX_CLUSTERS` (default 5) is for all projects
together.

The first worker of any cluster downloads `FJORD_KUBERNETES_WORKER_IMAGE` (the Ubuntu 24.04 cloud image, about 580 MiB)
into a volume in `fjord-vms`; the disks of all workers are copies of it. Another URL gets another volume, and the
old one can be deleted by hand.

```bash
helm repo add jetstack https://charts.jetstack.io
helm repo add clastix https://clastix.github.io/charts
helm install cert-manager jetstack/cert-manager --version v1.22.0 \
  -n cert-manager --create-namespace --set crds.enabled=true --wait
helm install kamaji clastix/kamaji --version 0.0.0-26.12.4 \
  -n kamaji-system --create-namespace -f values.yaml --wait
kubectl get datastore default   # READY must be true
```

Set `kamaji-etcd.persistentVolumeClaim.storageClassName` in `values.yaml` to a class of the cluster.

These are the versions installed on the kvirt cluster (`helm get values` on 2026-12-26 gave `values.yaml` except
`quotaBackendBytes`, which was added later and is not applied there yet):

| Image | Digest |
|---|---|
| `quay.io/jetstack/cert-manager-controller:v1.22.0` | `sha256:cf1702d844d598bb53e8a4dd4effe4f841b3794859283f82fb8f450dd0e46802` |
| `quay.io/jetstack/cert-manager-cainjector:v1.22.0` | `sha256:bdadc8b553f396f148ad62586b573f8faf47a1e4fc4891114374e1ac387aa7ca` |
| `quay.io/jetstack/cert-manager-webhook:v1.22.0` | `sha256:22153db422d5069ee492b77d62891e4b8b9ab9dd11f18eaee0ff24d4af89ee5b` |
| `docker.io/clastix/kamaji:26.12.4-edge` | `sha256:c9dca98417c0c780d37df03d0e904712241bb621c04945f03a4dc62589ee7063` |
| `quay.io/coreos/etcd:v3.6.12` | `sha256:702d7b4881c6da8e66ae010cb9fb11b20076d4842da63fa2259425e5a351f5b6` |

Before opening it to users:

- Kamaji's free releases are `edge` ones, meant for testing and evaluation.
- The backups of user clusters are on the same storage as their etcd, and restoring one was not tried on a cluster yet.
- Every cluster made since has an etcd of its own in `fjord-kubernetes` (128 MiB of data, a 2 GiB volume), so one that
  fills it up stops only itself. The `kamaji-etcd` of this chart is for the clusters from before, if any.
- `helm uninstall kamaji` deletes etcd's volume with these values, and with it every user cluster.

## Backups of user clusters

Fjord makes a CronJob `<cluster ID>-etcd-backup` in `fjord-kubernetes` with every cluster. It saves that cluster's etcd every
six hours, keeps 20, and goes with the cluster. The files hold the cluster's secrets. To make one now, and to see them:

```bash
id=k8s-...   # the cluster's ID in the console's address
kubectl -n fjord-kubernetes create job --from=cronjob/$id-etcd-backup $id-etcd-backup-now
kubectl -n fjord-kubernetes logs job/$id-etcd-backup-now   # "wrote /backup/etcd-....db.gz"
```

### Restore

This takes one cluster back to the time of the backup. Its API is down meanwhile; other clusters go on. Its etcd keeps what
it had as `data.lost` in the same volume. The job changes nothing when the file is missing or broken, or when there is
a `data.lost` from before.

```bash
deploy/dev/kamaji/restore-cluster.sh $id etcd-20261227T063000Z.db.gz
```

The script starts etcd again only after the job has completed. Afterwards the cluster has the nodes it had at the time of
the backup. With the cluster's kubeconfig, compare `kubectl get nodes` with the workers in the console:

- A node whose worker is gone came back with the backup: `kubectl delete node <name>`.
- A worker without a node joined after the backup: lower the number of workers in the console, and raise it again.

#### When it stops

It prints the log of the job and what it had done. Etcd stays stopped until you decide:

- The job did not complete, and the volume `data-$id-etcd-0` has no new `data.lost`: the old data is untouched. Correct the
  cause and run the script again, or go back to the old data with the commands below.
- The job completed: the backup is in place. The commands below finish it. Then delete the pods of the control plane:
  `kubectl -n fjord-kubernetes delete pod -l kamaji.clastix.io/name=$id`.
- There is a `data.lost` but no `data`: do not start etcd, which would begin empty. Move `data.lost` to `data` first.

```bash
kubectl -n fjord-kubernetes scale sts/$id-etcd --replicas=1
kubectl -n fjord-kubernetes patch cronjob $id-etcd-backup -p '{"spec":{"suspend":false}}'
```

#### Undo

To undo it, stop etcd again and, in a pod that has the volume `data-$id-etcd-0`, move `data` away and `data.lost` to `data`.
Delete `data.lost` once all is well: another restore needs it gone.
