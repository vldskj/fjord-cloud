<img src="docs/brand/logo.svg" alt="Fjord Cloud" height="48">

# Fjord Cloud

KubeVirt-backed private cloud platform.

## Current Status

This repository contains:

- Infra spike scripts for KubeVirt/CDI validation.
- Portal MVP scaffold with project, flavor, image, and VM inventory APIs.

## Local Development

Start PostgreSQL:

```bash
docker compose up -d postgres
```

Run the backend:

```bash
cd backend
FJORD_BOOTSTRAP_ADMIN_PASSWORD=fjord-admin FJORD_COOKIE_SECURE=false go run ./cmd/api
```

Run the frontend:

```bash
cd frontend
npm install
npm run dev
```

Log in as `admin` with that password; it has to be changed at the first login. `FJORD_BOOTSTRAP_ADMIN_PASSWORD` is
read only while there are no users, and the API does not start without both. `FJORD_COOKIE_SECURE=false` lets the
session cookie go over plain HTTP; leave it out where the console has HTTPS.

Health checks:

```bash
curl http://localhost:8080/healthz
curl http://localhost:8080/api/v1/health
```

Everything else needs a login. Log in once and send the cookie along:

```bash
curl -c cookies -H 'Content-Type: application/json' -d '{"id":"admin","password":"<password>"}' \
  http://localhost:8080/api/v1/auth/login
alias api='curl -b cookies'
```

Catalog APIs:

```bash
api http://localhost:8080/api/v1/projects
api http://localhost:8080/api/v1/flavors
api http://localhost:8080/api/v1/projects/platform/images
api -X POST http://localhost:8080/api/v1/projects/platform/images \
  -H 'Content-Type: application/json' \
  -d '{"name":"Ubuntu 24.04","osType":"linux","sourceUrl":"https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"}'
api -X DELETE http://localhost:8080/api/v1/projects/platform/images/platform-ubuntu-24-04
# Public images: every project can use them; only admins may change them
api http://localhost:8080/api/v1/admin/images
api -X POST http://localhost:8080/api/v1/admin/images \
  -H 'Content-Type: application/json' \
  -d '{"name":"Debian 12","osType":"linux","sourceUrl":"https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2"}'
api -X DELETE http://localhost:8080/api/v1/admin/images/public-debian-12
api http://localhost:8080/api/v1/projects/platform/vms
api http://localhost:8080/api/v1/projects/platform/vms/platform-api-01
api -X POST http://localhost:8080/api/v1/projects/platform/vms \
  -H 'Content-Type: application/json' \
  -d '{"name":"api-01","imageId":"platform-cirros","flavorId":"small"}'
api -X DELETE http://localhost:8080/api/v1/projects/platform/vms/platform-api-01
api http://localhost:8080/api/v1/projects/platform/networks
api -X POST http://localhost:8080/api/v1/projects/platform/networks \
  -H 'Content-Type: application/json' -d '{"name":"app","cidr":"10.20.0.0/16"}'
api -X POST http://localhost:8080/api/v1/projects/platform/networks/platform-app/subnets \
  -H 'Content-Type: application/json' -d '{"name":"web","cidr":"10.20.1.0/24","type":"private"}'
api http://localhost:8080/api/v1/projects/platform/networks/platform-app/subnets
```

An image is a name plus an http(s) URL and is `Ready` as soon as it is registered: CDI downloads the URL
into each VM's root disk when the VM is created, so the flavor's root disk must be larger than the image's
virtual size. An image that VMs still use cannot be deleted (409 `IMAGE_IN_USE`).

The VM create endpoint persists a VM record and prepares the KubeVirt/CDI resource
model. Set `FJORD_KUBEVIRT_ENABLED=true` to apply generated `DataVolume` and
`VirtualMachine` resources to Kubernetes. The delete endpoint removes KubeVirt
resources first and then deletes the database record.

KubeVirt provisioning settings:

```bash
FJORD_KUBEVIRT_ENABLED=true
KUBECONFIG=/home/cloudia/.kube/config
FJORD_KUBEVIRT_NAMESPACE=fjord-vms
FJORD_KUBEVIRT_STORAGE_CLASS=test-delete
FJORD_OVN_EXTERNAL_NETWORK=ovn-vpc-external-network
# Ranges a VPC CIDR must not overlap. The default covers the Cilium pod, service and kube-ovn
# internal ranges; add the node network when NAT egress uses it.
FJORD_RESERVED_CIDRS=10.244.0.0/16,10.96.0.0/12,10.16.0.0/16,100.64.0.0/16
# Internal ranges image URLs may lead to, such as an image server's; by default only public addresses. The pods that
# download images are held to the same by deploy/dev/image-import-policy.yaml, so add the range there too.
FJORD_IMAGE_ALLOWED_CIDRS=
# DNS servers for VMs on a VPC subnet. A VPC cannot reach the cluster DNS service, so set a resolver the
# VPC can reach (through the NAT gateway for public subnets). Empty keeps the cluster DNS.
FJORD_VM_DNS_SERVERS=10.0.0.2
# CoreDNS image of the DNS server each VPC gets, so its VMs find each other as <name>.vpc.internal. It passes other
# names on to FJORD_VM_DNS_SERVERS, or to the nodes' servers when that is empty. "none" removes the servers; VMs
# then ask FJORD_VM_DNS_SERVERS themselves from their next start on.
# A field added to one of these Deployments by hand, such as paused or a nodeSelector, stays: only what the API sets
# itself is put back.
# Containers take over a changed server or address when they are restarted from the console or the API.
FJORD_VPC_DNS_IMAGE=registry.k8s.io/coredns/coredns:v1.15.0@sha256:0a9d8c8ddf34347eb59aad9a8784f0710de88d6d112726d11d271f9bc6daca26
# The address VMs ask, in every VPC. Not a private one, and nothing VMs need may use it.
FJORD_VPC_DNS_ADDRESS=198.18.0.53
# The console shows admins what the nodes use, which each node's kubelet tells the API. true takes any certificate from
# them; without it kubelets need certificates signed by the cluster's CA (serverTLSBootstrap). How full the storage is
# comes from there too, and is right for a storage class on a shared server, such as NFS. With one that keeps volumes on
# the nodes' own disks (local-path), it can be the disk of the biggest node.
FJORD_KUBELET_INSECURE_TLS=false
# The volume claims of Fjord Cloud itself (database, backups), as namespace/name,... with those that a pod always mounts
# first. Admins see the storages (storage classes) they are in next to FJORD_KUBEVIRT_STORAGE_CLASS, and how full those
# are also while no VM is on. Empty: only that class, as VMs' disks tell. The API needs the right to get each claim by
# name, as in the Role of deploy/kvirt/backup.yaml. Where the database is in another storage class than the backups,
# name its claim here and in the Role too.
FJORD_STORAGE_CLAIMS=
# Access mode of VM root disks. ReadWriteMany (needs a storage class that supports it, such as NFS) lets
# KubeVirt live-migrate VMs; the default is ReadWriteOnce. Draining a node migrates VMs only if KubeVirt's
# eviction strategy is LiveMigrate.
FJORD_KUBEVIRT_DISK_ACCESS_MODE=ReadWriteOnce
# "on" lets admins move VMs to other hosts, as they run or by turning them off and on; the default is "off". Moving one
# as it runs needs disks with ReadWriteMany. Before turning it off see that no move goes on, as nothing would carry it
# through or give it up, and a VM that a move has turned off would stay off until its user starts it:
# SELECT id, vm_id FROM vm_moves WHERE ended_at IS NULL;
# One cut short may leave a VM that starts on some hosts only, with the annotation fjord-cloud.io/tied-by-move, which
# holds the nodeSelector and affinity its template had before. This version undoes that when the VM is next started, on
# or off; before going back to one without moves, put them back by hand:
# kubectl -n fjord-vms get vm -o json | jq -r '.items[] | select(.metadata.annotations["fjord-cloud.io/tied-by-move"]) | .metadata.name'
# The annotation fjord-cloud.io/halted-by-move does nothing by itself and may stay.
FJORD_VM_MOVES=off
# Image uploads: the largest file one may register (bytes, default 1 TiB), and CDI's upload proxy, whose
# certificate is checked against the CA in ConfigMap cdi/cdi-uploadproxy-signer-bundle. The API does not check
# the storage's free space before an upload: storage classes such as NFS report no capacity to Kubernetes. Keep
# this limit well under the free space of the image storage class (deploy/kvirt sets 20 GiB). The nginx in
# frontend/nginx.conf takes upload bodies up to 1 TiB; raise it too to go above that.
FJORD_IMAGE_UPLOAD_MAX_BYTES=1099511627776
FJORD_CDI_UPLOAD_PROXY_URL=https://cdi-uploadproxy.cdi.svc
# HAProxy image that runs a load balancer. Set it when the nodes cannot pull from Docker Hub.
FJORD_LOAD_BALANCER_IMAGE=docker.io/library/haproxy:3.4.10-alpine
# Containers run as Kata pods: the RuntimeClass they use, and the namespace they are in. Without the
# RuntimeClass (deploy/kvirt/containers.yaml has one) or without VPCs there are no containers. That one runs them on
# nodes with Kata and hardware virtualization, which you mark: kubectl label node NODE fjord-cloud.io/kvm=true
# Set serializeImagePulls: false in the kubelet configuration of these nodes. By default a node pulls one image at
# a time, so an address that does not answer keeps every other container there from starting for minutes.
FJORD_CONTAINER_RUNTIME_CLASS=kata-qemu
FJORD_CONTAINER_NAMESPACE=fjord-containers
```

A VM on a subnet uses that subnet as its only NIC and as the launcher pod's default network, so the guest
gets the subnet gateway as its default route over DHCP.

A VM without a subnet is on the cluster's pod network. It reaches public addresses and the cluster DNS only, no private
ranges such as an office network, and nothing connects to it (`deploy/dev/network-policies.yaml`). Its console works.

A VPC takes a private CIDR from /16 to /28 (inside 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16)
that must not overlap `FJORD_RESERVED_CIDRS`; its subnets must fall inside it.

Subnets can be `private` (isolated) or `public` (outbound SNAT egress via a kube-ovn VPC NAT gateway). Public subnets require kube-ovn's VPC NAT gateway feature and an external provider network configured at the infra layer.

What is on a subnet reaches nothing in `FJORD_EGRESS_BLOCKED_CIDRS` (by default the private ranges) but its own VPC,
floating IPs, and port 53 of the DNS servers for VMs. Two layers of rules see to that, each on its own: the subnets' own
(`spec.acls` of kube-ovn's Subnet), and the security groups `fjord-guard-<VPC ID>` and `fjord-guard-open`, which the API
makes and puts on every port. The second is in place once the API's log says
`security group sync: all N security groups are in the cluster as they should be, and set on all VMs`. Limits:

- Only the subnets' rules hold until a new port is in its group, for up to a minute after a load balancer's pod was made
  again, and while a group is being written.
- To a DNS server in the blocked ranges, protocols other than TCP, UDP and ICMP are held by the subnets' rules only.
- Both layers are rules in OVN and would be lost together with it. Nodes and storage servers need limits of their own.
- How long the connections of a running Kubernetes worker stop when the second layer first reaches it was not measured.

The default seeded `small` flavor is sized for the current VM-based test cluster:
`1 vCPU`, `512Mi` memory, and `2Gi` root disk.

Run tests:

```bash
make backend-test
make frontend-build
```

Run the Postgres-backed store integration test:

```bash
cd backend
FJORD_STORE_TEST_DATABASE_URL='postgres://fjord:fjord@localhost:5432/fjord?sslmode=disable' go test ./internal/store
```

Run the e2e tests against a cluster that runs Fjord Cloud. They create VPCs, VMs and floating IPs in the
`platform` project and delete them at the end. `TestAccounts` leaves a disabled user `e2e-member`:

```bash
cd backend
FJORD_E2E_API=http://<Fjord Cloud address>/api/v1 KUBECONFIG=<cluster kubeconfig> \
FJORD_E2E_USER=<admin> FJORD_E2E_PASSWORD=<password> \
  go test -tags e2e ./e2e -run 'TestLoadBalancer$' -v -count=1 -timeout 45m
```

- Leave out `-run` to run all of them. A run that hits `-timeout` or is interrupted leaves its resources behind.
- `FJORD_E2E_API`: without it the tests are skipped.
- `KUBECONFIG`: must be able to read Fjord Cloud's objects in the cluster. `TestLoadBalancer` also reads pod logs and
  deletes the pod of its own load balancer.
- `FJORD_E2E_USER`, `FJORD_E2E_PASSWORD`: an admin who has changed the temporary password. The console tests in
  `frontend/e2e` take the same two.
  On the kvirt cluster put `scripts/kvirt-e2e.py` before the command instead: it logs in as an account for tests,
  whose password is only in the cluster. `frontend/test-results` holds its session and, after a failure, traces with
  it: do not pass that folder on.
- `FJORD_E2E_DISK_ACCESS_MODE`: the access mode root disks must have. Empty skips that check.
- `TestProjectQuotas`, `TestKubernetesWorkerQuota` and `TestRequestsMeanWhatWasSeen` make a project each and delete it.
  The ID of a deleted project is not given out again, so they take a new one each time.
- `TestLoadBalancer` starts three small VMs. It and `TestFloatingIPs` are skipped when the cluster has no
  floating IP range.

## CI and Images

Every push to any branch runs the tests, including the store tests against Postgres, and the console build
(`.github/workflows/ci.yml`). When they pass, CI pushes linux/amd64 images tagged with the full commit hash:

- `ghcr.io/vldskj/fjord-api:<commit>`
- `ghcr.io/vldskj/fjord-web:<commit>`

There is no `latest` or `dev` tag. An API image from CI reports its commit as `version` in `/api/v1/health`.
The e2e tests need a real cluster and do not run in CI.

## Deploying to the kvirt Cluster

`deploy/kvirt` holds the settings of http://192.168.140.99 on top of `deploy/dev/fjord.yaml`. When a commit on
`main` passes CI and its images are pushed, CI renders these manifests with its hash and commits them to the
`deploy` branch. Flux (`deploy/flux/kvirt.yaml`), once installed and connected, applies that branch to the cluster.
Undo a deploy with `git revert` on `main`. If that takes a feature with database tables away, CI refuses to
publish it: delete what users made with the feature first, then push a commit whose message has a line
`Removes-Table: <table>` for each. The tables of monitoring hold
only measurements and are not counted, but a revert that also brings back the older `scripts/db-tables.sh` counts
them: it needs the lines for `vm_usage`, `vm_usage_rounds`, `host_usage`, `storage_usage`, `storage_readings` and `storage_answers`, and nothing has to be deleted. `deploy/rollback-checks`
covers features without tables of their own.

A deploy that changes `backend/internal/kubevirt/load_balancer.sh` restarts the pod of every load balancer once, which
closes all connections open through them. Undoing such a deploy does the same.

A version from before the subnets' own rules (`spec.acls` of kube-ovn's Subnet) leaves them as they are. After going
back to one, a subnet added to a VPC can be missing from the rules of the VPC's older subnets, and connections from
those to it are refused. Deploy a newer version again, which corrects the rules within a minute, or empty `spec.acls`
of the older subnets, which also takes away what the rules block.

A version from before the `fjord-guard` security groups leaves them in the cluster. They do no harm there: what it makes
new is held by the subnets' rules only. A newer version puts the groups right again.

Flux reverts what is changed by hand. To try a branch on this cluster, merge `main` into it, push, wait for CI, and:

```bash
./scripts/kvirt.sh try      # stops Flux and deploys the branch: images, settings and permissions
./scripts/kvirt.sh done     # back to main, and Flux runs again if it did before
./scripts/kvirt.sh status
```

Only one branch at a time gets the cluster; `try` refuses while another one holds it. `done` does not remove
objects or database tables that only the branch adds, and refuses while such a table has rows. The API makes the first
admin as soon as it starts, so a branch that adds accounts needs `DELETE FROM project_members; DELETE FROM sessions;
DELETE FROM users;` right before `done`.

To apply by hand, set `newTag` in `deploy/kvirt/kustomization.yaml` to a commit whose CI passed, then:

```bash
kubectl diff -k deploy/kvirt
kubectl apply -k deploy/kvirt
```

A starting API changes the database schema, and an older image may not run on the new one. The API therefore
starts only after a backup is written to the volume `fjord-postgres-backup`; there is one every six hours too, and
only those have what is in the audit log. The cluster page of the console shows when the last one of those succeeded.
[docs/database-restore.md](docs/database-restore.md) tells how to put a backup back: never load one into the
running API's database, as the API would delete what was made since. Postgres
and the namespaces are not part of `deploy/kvirt`. The API reads the database password from the Secret
`fjord-postgres`, which is only in the cluster.

VMs that boot with UEFI (Windows ones, installed from an ISO or made from such an image) keep their firmware
variables and TPM in a volume KubeVirt makes. KubeVirt needs a storage class for it in its own settings, which
are not part of `deploy/kvirt`; without one, and without a default storage class, it refuses such a VM:

```bash
KUBEVIRT_VM_STATE_STORAGE_CLASS=kvirt ./scripts/install-kubevirt.sh   # sets it on a new or existing KubeVirt
```

The VM detail then says so for such a VM. The state volume belongs to the VM and goes when it is deleted.

The API also does not start on a database without users unless the Secret `fjord-bootstrap-admin` has the first
admin's password (10 characters or more). Make it before the first deploy with accounts, also before a branch trial,
and keep it until `main` runs with accounts and the first admin has logged in there:

```bash
read -rs PASSWORD && printf %s "$PASSWORD" |
  kubectl -n fjord-system create secret generic fjord-bootstrap-admin --from-file=password=/dev/stdin
```

The first login asks for a new password. With `--from-literal=keep-password=true` as well, the password may be short and
stays. Use that only on a development cluster that nobody else can reach.

Before others can reach the console, change the password of `admin`, disable (not delete) the user `e2e-admin`, which
`scripts/kvirt-e2e.py` makes for tests and is an admin too, and delete the Secrets of both. The script would make its
account again with the first one:

```bash
kubectl -n fjord-system delete secret fjord-bootstrap-admin fjord-e2e-admin
```

### Changes that outlive their request

Every request but a read and an upload's stream runs to its end after the browser has gone, for at most 30 minutes
(`backend/internal/httpapi/finish_changes.go`): a VM, volume or snapshot half made would otherwise stay in the
database without its cluster side. So a change that was waiting for a lock, as on a VPC, still runs when it gets the
lock, though the person who asked has left. On a restart or a rollout the API takes no new requests and gives those
under way 75 seconds (`drainTimeout` in `backend/cmd/api`); the pod's `terminationGracePeriodSeconds` is 90.
Meanwhile the API keeps listening, answers its health check and turns new requests away with 503 `API_STOPPING`:
on the kvirt cluster a pod that fails its readiness probe while stopping loses the connections that came through its
Service within about 15 seconds, and a change running then lost its answer (a 502 from nginx) and could be done in the
cluster without being saved. Connections straight to the pod's address were kept.

Only one API changes things at a time. A deleted pod's replacement starts while the old one still finishes its
changes, and the locks that keep changes apart are each process's own: a new API's VPC DNS loop once put a DNS
server back into a subnet the old one was deleting. So an API first takes a Postgres advisory lock on a connection
of its own (`backend/internal/store/lead.go`), and applies the schema, starts its loops and listens only then; until
then it is not ready. When that connection fails, Postgres lets the lock go, and the API exits at once rather than
change things beside another. The connection asks Postgres for short keepalives and a TCP user timeout, so the lock
of a node that died goes after about 25 seconds, not two hours, also when Postgres was sending to it at the time
(measured with a cut client: over 300 seconds without the user timeout, 26 with it). An API that had to wait for the
lock waits 12 seconds more before it changes anything, the longest the one before it takes to notice that it lost
the lock (a check every 2 seconds that may take 6). One that gets the lock at once does not wait, as nobody held it.

This is a trade. An API that loses its lock stops in the middle of whatever it was doing, and what it did not finish
is left as a failed or half-made VM, volume or network for its user to delete; two APIs changing things side by side
could break what neither knows about. The deployment keeps the `Recreate` strategy for the same reason: with
`RollingUpdate` every release would start the new pod beside the old, and it would wait out the old pod's drain.

### When no admin can log in

Another admin resets a password in the console. When there is none, set one in the database; this logs the user out
everywhere and asks for a new password at the next login:

```bash
HASH=$(htpasswd -nBC 12 "" | tr -d ':\n')   # asks for the temporary password; from apache2-utils
kubectl -n fjord-system exec -i deploy/fjord-postgres -- psql -U fjord -d fjord -v ON_ERROR_STOP=1 -v hash="$HASH" <<'SQL'
BEGIN;
UPDATE users SET password_hash = :'hash', must_change_password = true, disabled = false, deleted_at = NULL,
  role = 'admin' WHERE id = 'admin';
DELETE FROM sessions WHERE user_id = 'admin';
COMMIT;
SQL
```

### HTTPS

The console is served over HTTP until there is a certificate for its address. Then it is on HTTPS too, on node port
30443. Restart `fjord-web` when the certificate is new or renewed:

```bash
kubectl -n fjord-system create secret tls fjord-web-tls --cert=<chain>.crt --key=<key>.key
kubectl -n fjord-system rollout restart deploy/fjord-web
```

HTTP stays open next to it. Once users reach the console over HTTPS on port 443, set `FJORD_HTTPS_ONLY=true` on
`fjord-web`, which sends HTTP there.

## Test Cluster Development

The current test cluster runs on `cloudia@192.168.160.81`. Dev-only cluster
manifests are in `deploy/dev`:

```bash
kubectl apply -f deploy/dev/fjord-namespaces.yaml
kubectl apply -f deploy/dev/postgres.yaml
kubectl apply -f deploy/dev/bootstrap-admin.yaml
kubectl apply -f deploy/dev/image-import-policy.yaml
```

On the control-plane VM, the backend can run against the cluster Postgres through
a local port-forward:

```bash
kubectl -n fjord-system port-forward svc/fjord-postgres 15432:5432
DATABASE_URL='postgres://fjord:fjord@127.0.0.1:15432/fjord?sslmode=disable' \
FJORD_API_ADDR='0.0.0.0:8080' \
FJORD_BOOTSTRAP_ADMIN_PASSWORD=fjord-admin FJORD_COOKIE_SECURE=false \
FJORD_KUBEVIRT_ENABLED=true \
KUBECONFIG=/home/cloudia/.kube/config \
FJORD_KUBEVIRT_NAMESPACE=fjord-vms \
FJORD_KUBEVIRT_STORAGE_CLASS=test-delete \
./fjord-api
```

The API creates real KubeVirt/CDI resources, but VM status is not yet reconciled
back from Kubernetes into the database.

## Infra Spike

See [docs/infra/kubevirt-infra-spike.md](docs/infra/kubevirt-infra-spike.md).
