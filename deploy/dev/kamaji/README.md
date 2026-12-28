# Kamaji for a dev cluster

Managed Kubernetes needs [Kamaji](https://github.com/clastix/kamaji), which runs the control planes of user
clusters, and cert-manager, which Kamaji needs. Both are installed by hand, and Flux does not manage them: the
data of every user cluster is in Kamaji's etcd, so a merge or a rollback must not touch it.

The API needs no restart when Kamaji is installed later: it looks for the TenantControlPlane CRD each time.

The feature is off until the API has `FJORD_KUBERNETES_VERSIONS`, such as `v1.37.4,v1.36.8`; changing it needs a
restart. This Kamaji runs versions up to v1.37. `FJORD_KUBERNETES_MAX_CLUSTERS` (default 5) is for all projects
together.

The first worker of any cluster downloads `FJORD_KUBERNETES_WORKER_IMAGE` (the Ubuntu 24.04 cloud image, about 580 MiB)
into a volume in `fjord-vms`; the disks of all workers are copies of it. Another URL gets another volume, and the
old one can be deleted by hand.

```bash
helm repo add jetstack https://charts.jetstack.io
helm install cert-manager jetstack/cert-manager --version v1.22.0 \
  -n cert-manager --create-namespace --set crds.enabled=true --wait
# Kamaji's chart repository has no chart of an edge release, only "0.0.0+latest", which changes. So: from the source.
helm repo add clastix https://clastix.github.io/charts   # the chart of etcd that it includes
git clone --depth 1 --branch 26.12.4-edge https://github.com/clastix/kamaji.git kamaji-src
helm dependency build kamaji-src/charts/kamaji
helm package kamaji-src/charts/kamaji --version 0.0.0-26.12.4 --app-version 26.12.4-edge
helm install kamaji ./kamaji-0.0.0-26.12.4.tgz \
  -n kamaji-system --create-namespace -f values.yaml --wait
kubectl get datastore default   # READY must be true
```

Set `kamaji-etcd.persistentVolumeClaim.storageClassName` in `values.yaml` to a class of the cluster.

These are the versions installed on the kvirt cluster (`helm get values` on 2026-12-26 gave `values.yaml` except
`quotaBackendBytes` and `extraArgs`, which were added later and are not applied there yet):

| Image | Digest |
|---|---|
| `quay.io/jetstack/cert-manager-controller:v1.22.0` | `sha256:cf1702d844d598bb53e8a4dd4effe4f841b3794859283f82fb8f450dd0e46802` |
| `quay.io/jetstack/cert-manager-cainjector:v1.22.0` | `sha256:bdadc8b553f396f148ad62586b573f8faf47a1e4fc4891114374e1ac387aa7ca` |
| `quay.io/jetstack/cert-manager-webhook:v1.22.0` | `sha256:22153db422d5069ee492b77d62891e4b8b9ab9dd11f18eaee0ff24d4af89ee5b` |
| `docker.io/clastix/kamaji:26.12.4-edge` | `sha256:c9dca98417c0c780d37df03d0e904712241bb621c04945f03a4dc62589ee7063` |
| `quay.io/coreos/etcd:v3.6.12` | `sha256:702d7b4881c6da8e66ae010cb9fb11b20076d4842da63fa2259425e5a351f5b6` |

That etcd is the shared one. Those of user clusters, their backups and `restore-cluster.yaml` use `DefaultEtcdImage` in
`backend/internal/config/config.go`, by digest. A new one there is for clusters made after that. Those that exist get
it from `upgrade-etcd.sh`, see below.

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

This takes one cluster back to the time of the backup. Its API is down meanwhile; other clusters go on.

```bash
deploy/dev/kamaji/restore-cluster.sh $id etcd-20261227T063000Z.db.gz
```

Before it stops anything, the script reads the file through and looks for room in the volume. Then it shows which cluster
goes back to when, and asks for the cluster's ID. It starts etcd again only after the job has completed.

Afterwards the cluster has the nodes it had at the time of the backup. With the cluster's kubeconfig, compare
`kubectl get nodes` with the workers in the console:

- A node whose worker is gone came back with the backup: `kubectl delete node <name>`.
- A worker without a node joined after the backup: lower the number of workers in the console, and raise it again.

A backup from before the last upgrade brings back data that the Kubernetes version before wrote. After it, the next upgrade
runs on data that may be two minor versions old. Whether that works was not tried.

Everything that was deleted in the cluster since the backup is back too, also Secrets, ServiceAccounts and RoleBindings that
were deleted to take access away. Tell the cluster's users the time of the backup, so that they delete those again.

The accounts of members come back as they were too. Fjord takes away those of people who no longer have the project, and
those a member has replaced since, within a minute of the cluster being up. Look at the cluster in the console before you
tell its users: it warns while one is left. A member whose kubeconfig stopped working gets a new one there.

#### Undo, and when it stops

```bash
deploy/dev/kamaji/restore-cluster.sh --undo $id
```

This goes back to the data that the last restore replaced, says from when that is, and starts the cluster. It works after a
restore that failed or was interrupted, and after one that worked. When the restore had not moved the data yet, the data
stays as it is and only etcd starts. Do not start etcd by hand instead: the job may still run and move the data under it.

When the script says that the backup is in place but the cluster is not up, `--finish $id` goes on from there.

#### What stays in the volume

Etcd uses the folder `data`. A restore keeps what it replaces as `data.before-<time>`, an undo as `data.undone-<time>`. The
time is when etcd stopped using it, so the folder has everything until then.

- `--list $id` shows them.
- `--undo $id <folder>` goes to any of them. An undo that was wrong is taken back so, with its `data.undone-<time>`.
- `--remove $id <folder>` deletes one. Do it as soon as the cluster is checked: until then the folder keeps the Secrets of
  its time, also those deleted or changed since. Nothing else has that data, and the script never deletes any by itself.

When there is no room for another restore, the script says so before it stops anything. `restoring-<time>` is a copy that a
failed restore did not finish; the backup still has it.

Only one run at a time works on a cluster. One that was killed leaves its lock, and the next says who took it and when:
`--unlock $id` takes it away.

While there is a lock, the console does not upgrade or delete the cluster. It says since when, and to an admin which script
it is. What was asked for just before the lock waits for its end. Workers can still be added and taken away. The API logs a
lock that is older than two hours.

### Upgrading the etcd of user clusters

```bash
deploy/dev/kamaji/upgrade-etcd.sh                 # which cluster has which
deploy/dev/kamaji/upgrade-etcd.sh $id             # one of them
deploy/dev/kamaji/upgrade-etcd.sh --all           # one after the other
deploy/dev/kamaji/upgrade-etcd.sh --back $id      # to the one before, with the data of now
```

Nothing starts it but an administrator: a cluster has one etcd, so its API is down until that is up again. Workers and what
runs on them go on. For each cluster the script

1. has every node that takes pods fetch the image, since a StatefulSet ends the old pod first,
2. refuses while a restore, a backup or an upgrade of the control plane is not finished,
3. makes a backup, which is checked as always,
4. changes etcd, and waits until the cluster's API says that it is ready,
5. changes the backup job, and makes a backup with it.

Nodes that are not Ready are left out, and a cluster whose etcd is on one is refused. `--back` goes on when a node cannot
fetch the old image. A run that was interrupted can be started again: it does what is missing, the backup at the end too.

The first that fails ends it, `--all` too, and the last line says how to go back. It shares its lock with
`restore-cluster.sh`; `restore-cluster.sh --unlock $id` takes away one that was left.

It goes from one patch version to another only. A new minor version may change the data so that the one before cannot read
it, and needs a way of its own.

## Kubeconfigs of members

Every member gets their own: a ServiceAccount `fjord-<user ID>-user` in the cluster's `kube-system`, with a token for 90
days. Fjord deletes the account when they lose the project. It also deletes accounts of that name that somebody makes in the
cluster: the name is for Fjord only. The console names those for an hour, and warns as long after something in the cluster
gave administrator rights back; a restart of the API forgets both. The administrator's certificate that Kamaji makes is given to
nobody and has no rights: Fjord keeps the ClusterRoleBinding `kubeadm:cluster-admins` there and empty, and works with
`super-admin.svc`. It goes on for the clusters there are when `FJORD_KUBERNETES_VERSIONS` is empty.

A Fjord version from before this needs the rights of that certificate, so `scripts/kvirt.sh done` refuses to go back to one
while there is a user cluster (`deploy/rollback-checks/kubernetes-access.sql`). Delete the clusters first.
