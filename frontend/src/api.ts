export type HealthResponse = {
  service: string;
  status: string;
  version: string;
  // False when the cluster has no VPC networking: VMs then only use the default pod network. Absent from
  // older APIs, which means true.
  vpcNetworking?: boolean;
  // False when public subnets cannot get out (no external network for NAT): only private subnets then.
  publicSubnets?: boolean;
  // True when an address range for floating IPs is set and the external network exists.
  floatingIps?: boolean;
  // True when the cluster serves volume snapshots. Absent from older APIs, which means false.
  snapshots?: boolean;
  // True when the storage class lets volumes and root disks grow. Absent from older APIs, which means false.
  volumeGrowth?: boolean;
  // True when the cluster can run containers. Absent from older APIs, which means false.
  containers?: boolean;
  // True when users can keep key pairs. Absent from older APIs, which means false.
  keyPairs?: boolean;
  // True when the API keeps what VMs use. Absent from older APIs, which means false.
  monitoring?: boolean;
  // True when the cluster can run Kubernetes clusters, of these versions, newest first. Absent from older APIs.
  kubernetes?: boolean;
  kubernetesVersions?: string[];
  // True when admins can move running VMs to other hosts. Absent from older APIs, which means false.
  vmMoves?: boolean;
  // True when the cloud has a backup store. Absent from older APIs, which means false.
  backups?: boolean;
};

// KeyPair is the public half of an SSH key that a user keeps. Each user has their own, in every project the same.
export type KeyPair = { id: string; name: string; type: string; fingerprint: string; publicKey: string; createdAt: string };

export type UsageRange = "1h" | "24h";

// UsagePoint is the average over a step that begins at at. What is not known is null, never 0. The rates are bytes a second.
export type UsagePoint = {
  at: string;
  state: "ok" | "off" | "unread";
  cpuPercent: number | null; // of all its vCPUs
  memoryBytes: number | null; // null too when the guest does not tell
  diskRead: number | null;
  diskWritten: number | null;
  netReceived: number | null;
  netSent: number | null;
};

// VMUsage has no points from before the VM was made.
export type VMUsage = { from: string; to: string; stepSeconds: number; points: UsagePoint[] };

export type Role = "admin" | "user";

export type Me = { id: string; displayName: string; role: Role; mustChangePassword: boolean };

export type User = {
  id: string;
  displayName: string;
  role: Role;
  disabled: boolean;
  mustChangePassword: boolean;
  createdAt: string;
  lastLoginAt: string | null;
  projects: { id: string; name: string }[]; // where they are a member; admins use every project
};

export type ProjectSummary = Project & {
  memberCount: number;
  // What its VMs, stopped ones too, containers and Kubernetes workers were given. An API that is still the version
  // before this console leaves these and the contents out.
  cpuMillis?: number;
  memoryBytes?: number;
  diskBytes?: number;
  contents?: ProjectContents;
  usage?: ProjectAmounts;
  quota?: ProjectAmounts;
};

export type QuotaResource =
  | "cpuMillis"
  | "memoryBytes"
  | "diskBytes"
  | "vms"
  | "containers"
  | "kubernetesClusters"
  | "kubernetesWorkers"
  | "snapshots"
  | "snapshotBytes"
  | "imageBytes"
  | "floatingIps"
  | "backups"
  | "backupBytes";

// ProjectAmounts is how much a project has, or in a quota may have. A quota has no limit for what it leaves out.
export type ProjectAmounts = Partial<Record<QuotaResource, number>>;

export type ProjectUsage = { usage: ProjectAmounts; quota: ProjectAmounts };

// QuotaExcess is one limit that a request would go over.
export type QuotaExcess = { resource: QuotaResource; requested: number; used: number; limit: number };

// ProjectContents counts what has to be deleted before a project is.
export type ProjectContents = {
  vms: number;
  containers: number;
  kubernetesClusters: number;
  volumes: number;
  snapshots: number;
  images: number;
  networks: number;
  loadBalancers: number;
  floatingIps: number;
  backups: number;
};

export type ProjectMember = { id: string; displayName: string; disabled: boolean; addedAt: string };

export type Project = {
  id: string;
  name: string;
  description: string;
  createdAt: string;
};

export type MachineType = {
  id: string;
  name: string;
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
  enabled: boolean;
  vmCount?: number; // admin listing only
};

export type AuditEntry = {
  id: number;
  at: string;
  userId: string; // empty for a login with an ID nobody has
  projectId: string;
  projectName: string; // as it was then
  action: string; // method and route
  targetId: string;
  targetName?: string; // as it was then; empty when not known
  status: number;
  errorCode: string;
  count: number;
  detail: string; // such as "name role:admin"
  result: "ok" | "refused" | "failed" | "cancelled" | "unknown";
};

export type AuditFilter = { projectId: string; result: string; q: string; since?: string; before?: number };

export type MachineTypeInput = {
  name: string;
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
};

export type Network = {
  id: string;
  projectId: string;
  name: string;
  cidr: string; // empty for VPCs created before VPC CIDRs existed
  // Ready, Provisioning, Failed, Missing (not in the cluster) or Unavailable (no VPC networking), read from the cluster.
  status: string;
  statusMessage?: string;
  createdAt: string;
};

export type Subnet = {
  id: string;
  networkId: string;
  projectId: string;
  name: string;
  cidr: string;
  gateway: string;
  type: "private" | "public";
  status: string;
  statusMessage?: string;
  createdAt: string;
};

export type SubnetInput = { name: string; cidr: string; type: "private" | "public" };

export type Image = {
  id: string;
  projectId: string;
  name: string;
  osType: string;
  sourceUrl: string;
  status: string; // Uploading | Importing | Ready | Failed
  createdAt: string;
  scope: "public" | "project"; // public images come from an admin and every project can use them
  virtualSizeBytes?: number; // missing when the size could not be read (non-qcow2 image)
  noCloudInit?: boolean; // makes no users, and takes no passwords or keys
  minRootDiskBytes?: number; // smallest machine type root disk that holds the image
  vmCount?: number; // admin listing only
  vmBackups?: number; // VM backups made with it, which it is needed to restore: own images, and public ones in the admin listing
  cacheStatus?: string;
  statusMessage?: string; // why the import failed
  statusReason?: string; // a code for statusMessage, when it has one
  sourceKind: "url" | "upload" | "snapshot";
  sourceSnapshotId?: string;
  sourceName?: string; // "<snapshot> (<vm>)" for an image made from a snapshot; kept after the snapshot goes
  format: "disk" | "iso";
  firmware: "bios" | "efi";
  progress?: number; // percent filled while importing, when known
};

export type VirtualMachine = {
  id: string;
  projectId: string;
  name: string;
  imageId: string;
  machineTypeId?: string; // absent when the size was entered instead of picked
  status: string;
  createdAt: string;
  subnetId?: string;
  // The VM's own size, saved at creation.
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
  privateIp?: string; // in the VM list only, while the VM runs
  revertingTo?: string; // the snapshot its root disk is being reverted to
  revertError?: string; // why the last revert of its root disk failed
  revertReason?: string; // a code for revertError, when it has one
  osType: string; // linux or windows
  firmware: string; // bios or efi
  // A VM installed from an ISO: imageId is the install ISO, still in CD-ROM 0 while installIsoAttached, and
  // driverIsoImageId the driver ISO in CD-ROM 1.
  installIsoAttached: boolean;
  driverIsoImageId?: string;
  // The key pair it was created with, as it was then.
  keyPairName?: string;
  keyPairFingerprint?: string;
  // A VM made from a backup: the backup, and until its disks are filled, where that is (Queued, Running, Cancelling,
  // Held, Failed) and why it failed or is held.
  sourceBackupId?: string;
  restoreState?: string;
  restoreError?: string;
  restoreReason?: string; // a code for restoreError, when it has one
};

export type MachineSize = {
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
};

// Whether users may enter a VM size instead of picking a machine type, and the largest size allowed.
export type CustomMachineTypeSettings = {
  enabled: boolean;
  maxCpu: number;
  maxMemoryBytes: number;
  maxRootDiskBytes: number;
};

export type RuntimeEvent = {
  type: string;
  reason: string;
  message: string;
};

export type VirtualMachineDetail = {
  virtualMachine: VirtualMachine;
  runtimeStatus: string;
  // Why a Paused VM is paused: IOError (a disk error), User (paused in the cluster) or Other.
  pauseReason?: "IOError" | "User" | "Other";
  failureReason: string;
  failureMessage: string;
  vmiPhase: string;
  vmiIp: string;
  nodeName: string;
  dataVolumePhase: string;
  dataVolumeStatus: string;
  pvcPhase: string;
  pvcCapacity: string;
  rootDiskGrowing?: boolean; // the cluster has not given the root disk rootDiskBytes yet
  rootDiskGrowMessage?: string; // what the cluster says against growing it
  consoleAvailable: boolean;
  subnet?: Subnet;
  network?: Network;
  securityGroups?: SecurityGroupRef[] | null;
  floatingIp?: { id: string; address: string };
  internalName?: string; // the VM's name inside its VPC
  events: RuntimeEvent[] | null; // null when the cluster reported none
  restarting?: boolean; // asked for, and its new instance is not there yet
  moving?: boolean; // an admin moves it to another host by turning it off and on
  movingRunning?: boolean; // an admin moves it to another host while it runs
  stateUnread?: boolean; // the cluster did not answer in time: what only it knows is left out
  // The disk that keeps the VM from starting, as it could not be made. A volume has its name.
  failedDisk?: { kind: "root" | "volume" | "installIso" | "driverIso" | "media"; name?: string };
  media?: MediaDrive; // the VM's own CD-ROM drive; missing when it could not be read
};

// MediaDrive is a VM's own CD-ROM drive, which an ISO goes in and out of also while the VM runs. A VM made before it
// has no drive until an ISO is put in while it is stopped.
export type MediaDrive = {
  drive: boolean;
  imageId?: string;
  status: "Empty" | "Inserting" | "Inserted" | "Ejecting" | "Failed";
  message?: string;
};

export type SecurityGroupRef = { id: string; name: string };

export type SecurityGroup = {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  name: string;
  description: string;
  isDefault: boolean; // made and deleted with its VPC
  inboundRuleCount: number;
  outboundRuleCount: number;
  vmCount: number;
  containerCount: number;
  createdAt: string;
};

export type RuleDirection = "inbound" | "outbound";
export type RuleProtocol = "tcp" | "udp" | "icmp" | "all";

export type SecurityGroupRuleInput = {
  direction: RuleDirection;
  protocol: RuleProtocol;
  portMin?: number; // tcp and udp only
  portMax?: number;
  // Exactly one of the two.
  remoteCidr?: string;
  remoteGroupId?: string;
  description: string;
};

export type SecurityGroupRule = {
  id: string;
  direction: RuleDirection;
  protocol: RuleProtocol;
  portMin: number | null;
  portMax: number | null;
  remoteCidr: string | null;
  remoteGroupId: string | null;
  remoteGroupName: string | null;
  description: string;
  createdAt: string;
};

// SecurityGroupVM is a VM or a container that uses a group.
export type SecurityGroupVM = {
  id: string;
  name: string;
  subnetId: string;
  subnetName: string;
  privateIp: string; // empty when a VM is off
  securityGroups: SecurityGroupRef[];
};

export type SecurityGroupDetail = SecurityGroup & { rules: SecurityGroupRule[]; vms: SecurityGroupVM[]; containers: SecurityGroupVM[]; addressesUnread?: boolean; applying?: boolean; rulesUnread?: boolean };

export type FloatingIP = {
  id: string;
  projectId: string;
  address: string;
  status: string; // Available (not attached) | Provisioning | Ready | Unknown
  createdAt: string;
  target: { type: string; id: string; name: string; networkId: string; networkName: string; privateIp: string } | null;
};

export type FloatingIPTargetType = "vm" | "load_balancer" | "container";

export type BalancingAlgorithm = "round_robin" | "least_connections" | "source_ip";

export type LoadBalancerTarget = {
  // Either the VM or the container is set; the other two are empty.
  vmId: string;
  vmName: string;
  containerId: string;
  containerName: string;
  privateIp: string; // empty while a VM is off
  status: string; // healthy | unhealthy | unknown
  blockedBySecurityGroup: boolean;
};

export type LoadBalancerListener = {
  port: number;
  targetPort: number;
  algorithm: BalancingAlgorithm;
  allowedCidrs: string[];
  targets: LoadBalancerTarget[];
};

export type LoadBalancerListenerInput = Omit<LoadBalancerListener, "targets"> & {
  vmIds: string[];
  containerIds: string[];
  vmCreatedAt?: Record<string, string>; // which VMs are meant, by ID
};

export type LoadBalancer = {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  subnetId: string;
  subnetName: string;
  name: string;
  privateIp: string;
  status: string; // Provisioning | Ready | Deleting | Unknown
  configNotApplied?: boolean; // its pod could not take the last change: it runs with the settings from before
  addressesUnread?: boolean; // the private IPs of VMs among the targets could not be read
  listeners: LoadBalancerListener[];
  floatingIp: { id: string; address: string } | null;
  createdAt: string;
};

export type RestartPolicy = "always" | "on_failure" | "never";

export type ContainerInput = {
  name: string;
  image: string;
  cpuMillis: number;
  memoryBytes: number;
  subnetId: string;
  securityGroupIds: string[];
  restartPolicy: RestartPolicy;
  command: string[]; // empty for the image's own
  env: { name: string; value: string }[];
};

export type KubernetesClusterInput = { name: string; version: string; subnetId: string; machineTypeId: string; workerCount: number };

export type KubernetesWorker = {
  id: string;
  version: string;
  status: string; // Creating | Ready | NotReady | Deleting
  reason: string; // why it is still Creating: NO_CAPACITY, or empty
  createdAt: string;
};

export type KubernetesCluster = KubernetesClusterInput & {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  subnetName: string;
  runningVersion: string; // what the API server runs, empty until it is up
  privateIp: string; // of the API, on port 6443
  workerSize: { cpu: number; memoryBytes: number; rootDiskBytes: number };
  workersWait: "" | "IMAGE" | "IMAGE_FAILED"; // why no worker is made
  workerCountChange: "any" | "fewer" | "none"; // how the count can change now
  workers: KubernetesWorker[]; // also those that come or go, so there may be more than workerCount
  status: string; // Creating | Running | Upgrading | Error | Deleting | Unknown
  stateUnread?: boolean; // the cluster did not answer in time: what only it knows is left out
  createdAt: string;
};

export type Container = Omit<ContainerInput, "securityGroupIds"> & {
  id: string;
  projectId: string;
  networkId: string;
  networkName: string;
  subnetName: string;
  subnetType: "private" | "public";
  diskBytes: number;
  privateIp: string;
  securityGroups: SecurityGroupRef[];
  floatingIp: { id: string; address: string } | null;
  createdAt: string;
  status: string; // Creating | Running | Restarting | Exited | Stopping | Stopped | Error | Deleting | Unknown
  reason: string; // why the status is Error, such as IMAGE_PULL_FAILED
  message: string; // the cluster's own wording
  exitCode: number | null; // of the last run that ended
  restartCount: number;
  startedAt: string | null;
  finishedAt: string | null;
  stateUnread?: boolean; // the cluster did not answer in time: what only it knows is left out
};

export type ConsoleCapability = {
  available: boolean;
  inUse: boolean; // another browser or client holds the serial console
  screenInUse?: boolean; // another browser holds the screen
  message: string;
};

export type PreflightCheck = {
  name: string;
  status: string;
  message: string;
};

export type PreflightResult = {
  status: string;
  checks: PreflightCheck[];
};

// A server that VMs run on. Only admins see hosts.
export type Host = {
  name: string;
  status: "Ready" | "NotReady" | "NoAnswer";
  // When it last said that it is there.
  heardAt?: string;
  cordoned: boolean;
  memoryPressure: boolean;
  diskPressure: boolean;
  // Why no VM can start there now; absent when they can.
  whyNoVms?: string;
  cores: number;
  memoryBytes: number;
  os: string;
  kubernetesVersion: string;
  // What VMs and containers were given there, used or not; absent when it could not be read.
  load?: { vms: number; vcpus: number; memoryBytes: number };
  // What can still be given out.
  freeMemoryBytes: number;
  // What it uses now; absent when that is not known.
  usage?: {
    at: string;
    cpuPercent: number | null;
    memoryBytes: number | null;
    memoryTotalBytes: number | null;
    diskBytes: number | null;
    diskTotalBytes: number | null;
  };
};

// HostUsage has no points from before the host was first read. The totals are 0 while they are not known.
export type HostUsage = Omit<VMUsage, "points"> & { points: HostUsagePoint[]; memoryTotalBytes: number; diskTotalBytes: number };
// In a point of a host, off is that it did not answer.
export type HostUsagePoint = Pick<UsagePoint, "at" | "state" | "cpuPercent" | "memoryBytes"> & { diskBytes: number | null };

// Somewhere volumes are made. Only admins see storages.
export type Storage = {
  name: string;
  kind: "nfs" | "other" | "unread"; // unread: the cluster did not say
  vmDisks: boolean;
  system: boolean; // has volumes of Fjord Cloud itself
  claim?: string; // the volume whose storage was never read: it has no name then
  // Empty when it has none.
  driver: string;
  server: string;
  path: string;
  state: "ok" | "low" | "veryLow" | "noAnswer" | "unknown";
  since: string | null; // of noAnswer
  usage: { at: string; usedBytes: number; totalBytes: number } | null; // the last there is, however old
  allocatedBytes: number | null; // null where no VMs' disks are
};

// StorageAmounts is what was given, by what it is for.
export type StorageAmounts = { rootDiskBytes: number; volumeBytes: number; imageBytes: number; snapshotBytes: number };
export type StorageDetail = Storage & {
  projects: Array<StorageAmounts & { projectId: string; projectName: string }>; // most first
  publicImageBytes: number;
};

export type StorageRange = UsageRange | "7d";
// In a point of a storage, off is that it did not answer. The total is 0 while it is not known.
export type StorageUsage = Omit<VMUsage, "points"> & {
  points: Array<Pick<UsagePoint, "at" | "state"> & { usedBytes: number | null }>;
  totalBytes: number;
};

export type HostVirtualMachine = {
  id: string;
  name: string;
  projectId: string;
  projectName: string;
  // The Kubernetes cluster a worker is of, whose name it then has.
  clusterId?: string;
  status: string;
  vcpus: number;
  memoryBytes: number;
  // Whether it can be moved to another host while it runs.
  movable: boolean;
  createdAt?: string;
};

// A move of a running VM to another host.
export type VMMove = {
  id: string;
  projectId: string;
  vmId: string;
  vmName: string;
  vmCreatedAt: string;
  fromHost: string;
  chosenHost: string; // empty for any
  restarts: boolean; // it is turned off and started there, not moved as it runs
  toHost: string; // where it went
  state: "Waiting" | "Moving" | "Stopping" | "Starting" | "Returning" | "Done" | "Failed" | "Canceled";
  reason: string;
  detail: string; // in the cluster's words
  createdAt: string;
  endedAt: string | null; // null while it goes on
  stopping: string; // why it is being given up, while it still goes on
};

export type HostDetail = Host & { virtualMachines: HostVirtualMachine[]; virtualMachinesUnread?: boolean };

export type CreateVirtualMachineRequest = {
  name: string;
  // Exactly one of the two: a disk image, or an ISO install onto a blank root disk (no cloud-init then).
  imageId?: string;
  boot?: { iso: string; driverIso?: string; osType: "linux" | "windows" };
  // Exactly one of the two.
  machineTypeId?: string;
  custom?: MachineSize;
  subnetId?: string;
  privateIp?: string; // any free address when absent
  securityGroupIds?: string[]; // the VPC's default group when absent
  cloudInit?: {
    username?: string;
    password?: string;
    // At most one of the two.
    sshPublicKey?: string;
    keyPairId?: string;
  };
  // New blank volumes, created and attached with the VM.
  volumes?: NewVolume[];
  // The first boot formats the new volumes and mounts them under /mnt/<name>.
  mountVolumes?: boolean;
};

export type Volume = {
  id: string;
  projectId: string;
  name: string;
  sizeBytes: number;
  vmId?: string; // the attached VM
  vmMoving?: boolean; // an admin moves that VM to another host; only a volume read by itself tells it
  // Creating | Available | Attaching | InUse | Detaching | Reverting | Failed | Missing
  status: string;
  statusMessage?: string;
  devicePath?: string; // where an attached volume shows up inside the guest
  sourceSnapshotId?: string; // the snapshot it was made from
  revertingTo?: string; // the snapshot it is being reverted to
  revertError?: string; // why the last revert failed
  revertReason?: string; // a code for revertError, when it has one
  growing?: boolean; // the cluster has not given the disk sizeBytes yet
  growMessage?: string; // what the cluster says against growing it
  stateUnread?: boolean; // the cluster did not answer in time: status is what the database alone implies
  sourceBackupId?: string; // the backup it was made from
  // Queued | Running | Cancelling while it is filled from its backup (status is then Restoring); Failed if that failed;
  // Held when it may hold data it was not filled with (status is then Held), until its owner keeps it or deletes it.
  restoreState?: string;
  restoreError?: string;
  restoreReason?: string; // a code for restoreError, when it has one
  createdAt: string;
};

export type Backup = {
  id: string;
  projectId: string;
  name: string;
  kind: "volume" | "vm";
  sourceId: string;
  sourceName: string; // kept after the volume or VM is deleted
  // For a VM's backup: its disks in order, the root disk first, and what it keeps of the VM.
  parts?: BackupPart[];
  vm?: BackupVM;
  sizeBytes: number;
  storedBytes?: number; // the size of its files, once copied
  // Queued | Running | Ready | Failed | Cancelling | Deleting
  status: string;
  statusMessage?: string;
  statusReason?: string; // a code for statusMessage, when it has one
  progressBytes?: number;
  storeState?: "present" | "missing"; // what the last store check found, for a ready one
  createdBy?: string;
  createdAt: string;
  startedAt?: string;
  finishedAt?: string;
};

export type BackupPart = {
  kind: "rootdisk" | "volume";
  volumeId?: string;
  name: string;
  sizeBytes: number;
};

export type BackupVM = {
  imageId: string;
  machineTypeId?: string;
  cpu: number;
  memoryBytes: number;
  rootDiskBytes: number;
  subnetId?: string;
  osType: string;
  firmware: string;
};

// BackupStoreView is the backup store as the console sees it. known is false until a check found this cloud's mark.
export type BackupStoreView = {
  known: boolean;
  storage: "same" | "other" | "unknown"; // whether it sits on the storage of the disks
  stuck: boolean; // the line waits on a pod that will not end
  stuckSince?: string;
  checkedAt?: string;
  // Admins only.
  checkError?: string;
  freeBytes?: number;
  totalBytes?: number;
  readMiBps?: number;
  waiting?: number; // copies waiting or running
};

export type Snapshot = {
  id: string;
  projectId: string;
  name: string;
  source: "volume" | "rootdisk";
  // Of a volume snapshot.
  volumeId: string;
  volumeName: string; // kept after the volume is deleted
  // Of a root disk snapshot; vmId is gone once the VM is deleted.
  vmId?: string;
  vmName?: string;
  sizeBytes: number; // the volume's size, which a volume made from it gets
  storedBytes?: number; // compressed size it takes, once ready
  holdsDisk?: boolean; // its disk cannot start to be used, change or go: it was never ready, and is being taken or failed
  // Creating | Ready | Failed | Missing | Unknown
  status: string;
  statusMessage?: string;
  statusReason?: string; // a code for statusMessage, when it has one
  stateUnread?: boolean; // the cluster did not answer in time: status is what the database alone implies
  createdAt: string;
};

export type NewVolume = { name: string; sizeGiB: number };

export type CreateImageRequest = {
  name: string;
  osType?: string; // defaults to the source VM's for a snapshot or a VM
  source?: "url" | "upload" | "snapshot" | "vm"; // url when left out
  sourceUrl?: string;
  snapshotId?: string; // a ready root disk snapshot
  vmId?: string; // a stopped VM, snapshotted first
  format?: "disk" | "iso"; // disk when left out
  // An upload's file, sent next with PUT to imageUploadPath: its name, size and first 512 bytes in base64.
  fileName?: string;
  fileBytes?: number;
  header?: string;
};

// imageUploadPath is where an uploaded image's file goes: projectId null for a public image.
export const imageUploadPath = (projectId: string | null, imageId: string) =>
  `${import.meta.env.VITE_API_BASE_URL ?? ""}/api/v1${projectId ? `/projects/${projectId}` : "/admin"}/images/${imageId}/upload`;

// Same origin by default: nginx (deployed) and the Vite dev server (npm run dev) proxy /api to the API.
const apiBaseUrl = import.meta.env.VITE_API_BASE_URL ?? "";

// ApiError carries the backend's error code (e.g. SUBNET_CIDR_OVERLAP) so the UI can explain the failure.
export class ApiError extends Error {
  constructor(
    readonly code: string,
    readonly status: number,
    message: string,
    readonly leftovers: string[] = [], // what the cluster still has of a project, when that is why it is not deleted
    readonly retryAfter = 0, // seconds until the same is let through, when the API says so
    readonly exceeded: QuotaExcess[] = [], // the limits a refused request would go over
    readonly line = 0, // of a field with several lines, counted from 1, when that one is refused
    readonly existing = "", // the name of what there is already
    readonly diskBytes = 0, // how large a disk is already, when a grow is refused for it
    readonly reason = "", // the code of what kept a volume that was made from being attached
  ) {
    super(message);
  }
}

// READ_TIMEOUT is the code of a read that was given up.
export const READ_TIMEOUT = "READ_TIMEOUT";

// send answers with a response that is not an error.
async function send(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<Response> {
  let response: Response;
  try {
    response = await fetch(`${apiBaseUrl}/api/v1${path}`, {
      method,
      headers: body === undefined ? undefined : { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    });
  } catch (error) {
    throw new ApiError("NETWORK_ERROR", 0, error instanceof Error ? error.message : "network error");
  }
  if (!response.ok) {
    let code = "";
    let leftovers: string[] | undefined;
    let exceeded: QuotaExcess[] | undefined;
    let line: number | undefined;
    let existing: string | undefined;
    let diskBytes = 0;
    let reason: string | undefined;
    let message = `${method} ${path}: ${response.status}`;
    try {
      const payload = (await response.json()) as {
        error?: { code?: string; message?: string; leftovers?: string[]; exceeded?: QuotaExcess[]; line?: number; name?: string; diskBytes?: number; reason?: string };
      };
      code = payload.error?.code ?? "";
      message = payload.error?.message ?? message;
      leftovers = payload.error?.leftovers;
      exceeded = payload.error?.exceeded;
      line = payload.error?.line;
      existing = payload.error?.name;
      diskBytes = payload.error?.diskBytes ?? 0;
      reason = payload.error?.reason;
    } catch {
      // Not a JSON error body (e.g. a proxy error page).
    }
    throw new ApiError(code, response.status, message, leftovers, Number(response.headers.get("Retry-After")) || 0, exceeded, line, existing, diskBytes, reason);
  }
  return response;
}

// How long a read may take. The API gives up on each thing it reads in the cluster after 3 seconds, and a page of it can
// need a few of them one after the other; a browser also keeps reads back while 6 others are under way.
const READ_LIMIT_MS = 30_000;

// limited ends a read, its body included, that takes too long or that signal cancels. Changes have no limit: nobody could
// tell whether one that was cut off was made.
async function limited<T>(signal: AbortSignal | undefined, read: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const stop = new AbortController();
  const cancel = () => stop.abort();
  let late = false;
  const timer = window.setTimeout(() => {
    late = true;
    stop.abort();
  }, READ_LIMIT_MS);
  if (signal?.aborted) {
    cancel();
  }
  signal?.addEventListener("abort", cancel);
  try {
    return await read(stop.signal);
  } catch (error) {
    throw late ? new ApiError(READ_TIMEOUT, 0, "the API did not answer in time") : error;
  } finally {
    window.clearTimeout(timer);
    signal?.removeEventListener("abort", cancel);
  }
}

async function request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const response = await send(method, path, body, signal);
  if (response.status === 204 || response.status === 202) {
    return undefined as T;
  }
  const text = await response.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

async function data<T>(method: string, path: string, body?: unknown): Promise<T> {
  const payload = await request<{ data: T }>(method, path, body);
  return payload.data;
}

function read<T>(path: string, signal?: AbortSignal): Promise<T> {
  return limited(signal, (stop) => request<T>("GET", path, undefined, stop));
}

async function readData<T>(path: string, signal?: AbortSignal): Promise<T> {
  return (await read<{ data: T }>(path, signal)).data;
}

const vmPath = (projectId: string, vmId: string) => `/projects/${projectId}/vms/${vmId}`;
const kubernetesPath = (projectId: string, id: string) => `/projects/${projectId}/kubernetes-clusters/${id}`;
const containerPath = (projectId: string, id: string) => `/projects/${projectId}/containers/${id}`;

// only makes a delete mean the one that was seen. VMs, images, VPCs and subnets that are deleted and made again under the
// same name have the same ID.
const only = (createdAt: string) => `?createdAt=${encodeURIComponent(createdAt)}`;
// onlyVM is the same for a VM that the body names.
const onlyVM = (createdAt?: string) => (createdAt ? `?vmCreatedAt=${encodeURIComponent(createdAt)}` : "");

export const api = {
  projectUsage: (projectId: string, signal?: AbortSignal) => readData<ProjectUsage>(`/projects/${projectId}/usage`, signal),
  health: (signal?: AbortSignal) => read<HealthResponse>("/health", signal),
  // Null when nobody is logged in.
  me: (signal?: AbortSignal) =>
    readData<Me>("/auth/me", signal).catch((error: unknown) => {
      if (error instanceof ApiError && error.status === 401) {
        return null;
      }
      throw error;
    }),
  login: (login: { id: string; password: string; remember: boolean }) => data<Me>("POST", "/auth/login", login),
  logout: () => request<void>("POST", "/auth/logout"),
  changePassword: (current: string, next: string) => request<void>("PUT", "/auth/password", { current, new: next }),

  keyPairs: (signal?: AbortSignal) => readData<KeyPair[]>("/key-pairs", signal),
  createKeyPair: (name: string, publicKey: string) => data<KeyPair>("POST", "/key-pairs", { name, publicKey }),
  deleteKeyPair: (id: string) => request<void>("DELETE", `/key-pairs/${id}`),

  preflight: (signal?: AbortSignal) => readData<PreflightResult>("/preflight", signal),
  projects: (signal?: AbortSignal) => readData<Project[]>("/projects", signal),
  machineTypes: (signal?: AbortSignal) => readData<MachineType[]>("/machine-types", signal),
  // Includes hidden machine types, for showing the size of VMs created before a machine type was hidden.
  allMachineTypes: (signal?: AbortSignal) => readData<MachineType[]>("/machine-types?includeDisabled=true", signal),
  customMachineType: (signal?: AbortSignal) => readData<CustomMachineTypeSettings>("/machine-types/custom", signal),

  networks: (projectId: string, signal?: AbortSignal) => readData<Network[]>(`/projects/${projectId}/networks`, signal),
  // The subnets are created with the VPC; if one fails, the API removes the VPC again.
  createNetwork: (projectId: string, network: { name: string; cidr: string; subnets: SubnetInput[] }) =>
    data<Network & { subnets: Subnet[] }>("POST", `/projects/${projectId}/networks`, network),
  deleteNetwork: (projectId: string, networkId: string, createdAt: string) =>
    request<void>("DELETE", `/projects/${projectId}/networks/${networkId}${only(createdAt)}`),
  subnets: (projectId: string, networkId: string, signal?: AbortSignal) =>
    readData<Subnet[]>(`/projects/${projectId}/networks/${networkId}/subnets`, signal),
  createSubnet: (projectId: string, networkId: string, subnet: SubnetInput) =>
    data<Subnet>("POST", `/projects/${projectId}/networks/${networkId}/subnets`, subnet),
  deleteSubnet: (projectId: string, networkId: string, subnetId: string, createdAt: string) =>
    request<void>("DELETE", `/projects/${projectId}/networks/${networkId}/subnets/${subnetId}${only(createdAt)}`),

  images: (projectId: string, signal?: AbortSignal) => readData<Image[]>(`/projects/${projectId}/images`, signal),
  createImage: (projectId: string, image: CreateImageRequest, vmCreatedAt?: string) =>
    data<Image>("POST", `/projects/${projectId}/images${onlyVM(vmCreatedAt)}`, image),
  deleteImage: (projectId: string, imageId: string, createdAt: string) =>
    request<void>("DELETE", `/projects/${projectId}/images/${imageId}${only(createdAt)}`),

  vms: (projectId: string, signal?: AbortSignal) => readData<VirtualMachine[]>(`/projects/${projectId}/vms`, signal),
  vm: (projectId: string, vmId: string, signal?: AbortSignal) => readData<VirtualMachineDetail>(vmPath(projectId, vmId), signal),
  vmUsage: (projectId: string, vmId: string, range: UsageRange, signal?: AbortSignal) =>
    readData<VMUsage>(`${vmPath(projectId, vmId)}/usage?range=${range}`, signal),
  createVM: (projectId: string, vm: CreateVirtualMachineRequest) =>
    data<VirtualMachine>("POST", `/projects/${projectId}/vms`, vm),
  // volumeIds are the attached volumes the delete takes with the VM.
  deleteVM: (projectId: string, vmId: string, createdAt: string, volumeIds?: string[]) =>
    request<void>("DELETE", `${vmPath(projectId, vmId)}${only(createdAt)}${volumeIds?.length ? `&volumes=${volumeIds.map(encodeURIComponent).join(",")}` : ""}`),
  startVM: (projectId: string, vmId: string, createdAt: string) =>
    request<void>("POST", `${vmPath(projectId, vmId)}/start${only(createdAt)}`),
  stopVM: (projectId: string, vmId: string, createdAt: string) =>
    request<void>("POST", `${vmPath(projectId, vmId)}/stop${only(createdAt)}`),
  // Powers a stopping or deleting VM off at once, without waiting for its guest.
  forceStopVM: (projectId: string, vmId: string, createdAt: string) =>
    request<void>("POST", `${vmPath(projectId, vmId)}/force-stop${only(createdAt)}`),
  restartVM: (projectId: string, vmId: string, createdAt: string) =>
    request<void>("POST", `${vmPath(projectId, vmId)}/restart${only(createdAt)}`),
  // Takes an ISO out of a stopped VM: CD-ROM 0 holds the install ISO, 1 the driver ISO.
  ejectCdrom: (projectId: string, vmId: string, index: 0 | 1, createdAt: string) =>
    request<void>("DELETE", `${vmPath(projectId, vmId)}/cdroms/${index}${only(createdAt)}`),
  // Puts an ISO in the VM's own drive, in place of any there, or takes it out.
  insertMedia: (projectId: string, vmId: string, imageId: string, createdAt: string) =>
    request<void>("PUT", `${vmPath(projectId, vmId)}/cdrom${only(createdAt)}`, { imageId }),
  ejectMedia: (projectId: string, vmId: string, createdAt: string) => request<void>("DELETE", `${vmPath(projectId, vmId)}/cdrom${only(createdAt)}`),
  console: (projectId: string, vmId: string, signal?: AbortSignal) => readData<ConsoleCapability>(`${vmPath(projectId, vmId)}/console`, signal),
  bootLog: (projectId: string, vmId: string, signal?: AbortSignal) => readData<{ log: string }>(`${vmPath(projectId, vmId)}/console/log`, signal),

  securityGroups: (projectId: string, signal?: AbortSignal) => readData<SecurityGroup[]>(`/projects/${projectId}/security-groups`, signal),
  securityGroup: (projectId: string, id: string, signal?: AbortSignal) => readData<SecurityGroupDetail>(`/projects/${projectId}/security-groups/${id}`, signal),
  createSecurityGroup: (projectId: string, group: { name: string; description: string; networkId: string }) =>
    data<SecurityGroup>("POST", `/projects/${projectId}/security-groups`, group),
  deleteSecurityGroup: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/security-groups/${id}`),
  // All of the rules are added, or none.
  addSecurityGroupRules: (projectId: string, groupId: string, rules: SecurityGroupRuleInput[]) =>
    data<SecurityGroupRule[]>("POST", `/projects/${projectId}/security-groups/${groupId}/rules`, { rules }),
  // All of the rules are deleted, or none.
  deleteSecurityGroupRules: (projectId: string, groupId: string, ruleIds: string[]) =>
    request<void>("POST", `/projects/${projectId}/security-groups/${groupId}/rules/delete`, { ruleIds }),
  setVMSecurityGroups: (projectId: string, vmId: string, securityGroupIds: string[], createdAt: string) =>
    data<SecurityGroupRef[]>("PUT", `${vmPath(projectId, vmId)}/security-groups${only(createdAt)}`, { securityGroupIds }),

  kubernetesClusters: (projectId: string, signal?: AbortSignal) => readData<KubernetesCluster[]>(`/projects/${projectId}/kubernetes-clusters`, signal),
  kubernetesCluster: (projectId: string, id: string, signal?: AbortSignal) => readData<KubernetesCluster>(kubernetesPath(projectId, id), signal),
  createKubernetesCluster: (projectId: string, cluster: KubernetesClusterInput) =>
    data<KubernetesCluster>("POST", `/projects/${projectId}/kubernetes-clusters`, cluster),
  deleteKubernetesCluster: (projectId: string, id: string) => request<void>("DELETE", kubernetesPath(projectId, id)),
  upgradeKubernetesCluster: (projectId: string, id: string, version: string) => request<void>("PUT", `${kubernetesPath(projectId, id)}/version`, { version }),
  setKubernetesWorkerCount: (projectId: string, id: string, workerCount: number) =>
    request<void>("PUT", `${kubernetesPath(projectId, id)}/worker-count`, { workerCount }),
  kubeconfig: (projectId: string, id: string) =>
    limited(undefined, async (signal) => (await send("GET", `${kubernetesPath(projectId, id)}/kubeconfig`, undefined, signal)).blob()),
  containers: (projectId: string, signal?: AbortSignal) => readData<Container[]>(`/projects/${projectId}/containers`, signal),
  container: (projectId: string, id: string, signal?: AbortSignal) => readData<Container>(containerPath(projectId, id), signal),
  createContainer: (projectId: string, container: ContainerInput) => data<Container>("POST", `/projects/${projectId}/containers`, container),
  deleteContainer: (projectId: string, id: string) => request<void>("DELETE", containerPath(projectId, id)),
  startContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/start`),
  stopContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/stop`),
  restartContainer: (projectId: string, id: string) => request<void>("POST", `${containerPath(projectId, id)}/restart`),
  setContainerImage: (projectId: string, id: string, image: string) => request<void>("PUT", `${containerPath(projectId, id)}/image`, { image }),
  setContainerSecurityGroups: (projectId: string, id: string, securityGroupIds: string[]) =>
    data<Container>("PUT", `${containerPath(projectId, id)}/security-groups`, { securityGroupIds }),
  // The response goes on until the current run ends or signal cancels it.
  containerLogs: (projectId: string, id: string, signal: AbortSignal) =>
    send("GET", `${containerPath(projectId, id)}/logs?follow=1`, undefined, signal),

  loadBalancers: (projectId: string, signal?: AbortSignal) => readData<LoadBalancer[]>(`/projects/${projectId}/load-balancers`, signal),
  loadBalancer: (projectId: string, id: string, signal?: AbortSignal) => readData<LoadBalancer>(`/projects/${projectId}/load-balancers/${id}`, signal),
  createLoadBalancer: (projectId: string, body: { name: string; subnetId: string; listeners: LoadBalancerListenerInput[] }) =>
    data<LoadBalancer>("POST", `/projects/${projectId}/load-balancers`, body),
  replaceListeners: (projectId: string, id: string, listeners: LoadBalancerListenerInput[]) =>
    data<LoadBalancer>("PUT", `/projects/${projectId}/load-balancers/${id}/listeners`, { listeners }),
  deleteLoadBalancer: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/load-balancers/${id}`),
  floatingIps: (projectId: string, signal?: AbortSignal) => readData<FloatingIP[]>(`/projects/${projectId}/floating-ips`, signal),
  allocateFloatingIp: (projectId: string) => data<FloatingIP>("POST", `/projects/${projectId}/floating-ips`),
  releaseFloatingIp: (projectId: string, id: string) => request<void>("DELETE", `/projects/${projectId}/floating-ips/${id}`),
  attachFloatingIp: (projectId: string, id: string, target: { type: FloatingIPTargetType; id: string }, vmCreatedAt?: string) =>
    data<FloatingIP>("PUT", `/projects/${projectId}/floating-ips/${id}/target${onlyVM(vmCreatedAt)}`, target),
  detachFloatingIp: (projectId: string, id: string) => data<FloatingIP>("DELETE", `/projects/${projectId}/floating-ips/${id}/target`),

  volumes: (projectId: string, signal?: AbortSignal) => readData<Volume[]>(`/projects/${projectId}/volumes`, signal),
  volume: (projectId: string, volumeId: string, signal?: AbortSignal) => readData<Volume>(`/projects/${projectId}/volumes/${volumeId}`, signal),
  // vmId attaches the new volume right away.
  createVolume: (projectId: string, volume: NewVolume & { vmId?: string }, vmCreatedAt?: string) =>
    data<Volume>("POST", `/projects/${projectId}/volumes${onlyVM(vmCreatedAt)}`, volume),
  deleteVolume: (projectId: string, volumeId: string) => request<void>("DELETE", `/projects/${projectId}/volumes/${volumeId}`),
  attachVolume: (projectId: string, volumeId: string, vmId: string, vmCreatedAt?: string) =>
    request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/attach${onlyVM(vmCreatedAt)}`, { vmId }),
  detachVolume: (projectId: string, volumeId: string) => request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/detach`),
  // A disk only grows, never shrinks. The answer is 202, read as nothing: the page loads the disk again.
  growVolume: (projectId: string, volumeId: string, sizeGiB: number) =>
    request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/grow`, { sizeGiB }),
  growRootDisk: (projectId: string, vmId: string, createdAt: string, sizeGiB: number) =>
    request<void>("POST", `/projects/${projectId}/vms/${vmId}/grow-root-disk${only(createdAt)}`, { sizeGiB }),
  // A volume made from a snapshot has the snapshot's size.
  createVolumeFromSnapshot: (projectId: string, input: { name: string; snapshotId: string; vmId?: string }, vmCreatedAt?: string) =>
    data<Volume>("POST", `/projects/${projectId}/volumes${onlyVM(vmCreatedAt)}`, input),
  snapshots: (projectId: string, signal?: AbortSignal) => readData<Snapshot[]>(`/projects/${projectId}/snapshots`, signal),
  snapshot: (projectId: string, snapshotId: string, signal?: AbortSignal) => readData<Snapshot>(`/projects/${projectId}/snapshots/${snapshotId}`, signal),
  createSnapshot: (projectId: string, input: { name: string; volumeId: string }) =>
    data<Snapshot>("POST", `/projects/${projectId}/snapshots`, input),
  deleteSnapshot: (projectId: string, snapshotId: string) => request<void>("DELETE", `/projects/${projectId}/snapshots/${snapshotId}`),
  backups: (projectId: string, signal?: AbortSignal) => read<{ data: Backup[]; store: BackupStoreView }>(`/projects/${projectId}/backups`, signal),
  backup: (projectId: string, backupId: string, signal?: AbortSignal) =>
    read<{ data: Backup; volumes: Volume[] }>(`/projects/${projectId}/backups/${backupId}`, signal),
  // Backs up a volume, or a stopped VM with its attached volumes: give one of volumeId and vmId.
  createBackup: (projectId: string, input: { name: string; volumeId?: string; vmId?: string }) =>
    data<Backup>("POST", `/projects/${projectId}/backups`, input),
  // Makes a VM from a VM's backup, stopped, with blank disks the backup line fills.
  createVMFromBackup: (projectId: string, backupId: string, input: { name: string; subnetId?: string }) =>
    data<VirtualMachine>("POST", `/projects/${projectId}/backups/${backupId}/vms`, input),
  vmBackupEstimate: (projectId: string, vmId: string, signal?: AbortSignal) =>
    readData<{ seconds: number }>(`/projects/${projectId}/vms/${vmId}/backup-estimate`, signal),
  cancelVMRestore: (projectId: string, vmId: string) => request<void>("POST", `/projects/${projectId}/vms/${vmId}/restore/cancel`),
  acceptVMRestore: (projectId: string, vmId: string) =>
    request<{ data: VirtualMachine }>("POST", `/projects/${projectId}/vms/${vmId}/restore/accept`).then((r) => r.data),
  // Cancels a backup that waits or is being made; deletes the files of a ready or failed one.
  deleteBackup: (projectId: string, backupId: string) => request<void>("DELETE", `/projects/${projectId}/backups/${backupId}`),
  createVolumeFromBackup: (projectId: string, backupId: string, input: { name: string }) =>
    data<Volume>("POST", `/projects/${projectId}/backups/${backupId}/volumes`, input),
  // About how long a backup of the volume, asked for now, would hold it; 0 when it cannot be told.
  backupEstimate: (projectId: string, volumeId: string, signal?: AbortSignal) =>
    readData<{ seconds: number }>(`/projects/${projectId}/volumes/${volumeId}/backup-estimate`, signal),
  cancelRestore: (projectId: string, volumeId: string) => request<void>("POST", `/projects/${projectId}/volumes/${volumeId}/restore/cancel`),
  acceptRestore: (projectId: string, volumeId: string) =>
    request<{ data: Volume }>("POST", `/projects/${projectId}/volumes/${volumeId}/restore/accept`).then((r) => r.data),
  revertVolume: (projectId: string, volumeId: string, snapshotId: string) =>
    request<Volume>("POST", `/projects/${projectId}/volumes/${volumeId}/revert`, { snapshotId }),
  cancelRevert: (projectId: string, volumeId: string) => request<void>("DELETE", `/projects/${projectId}/volumes/${volumeId}/revert`),
  createRootDiskSnapshot: (projectId: string, input: { name: string; vmId: string }, vmCreatedAt?: string) =>
    data<Snapshot>("POST", `/projects/${projectId}/snapshots${onlyVM(vmCreatedAt)}`, input),
  revertVM: (projectId: string, vmId: string, snapshotId: string, createdAt?: string) =>
    request<VirtualMachine>("POST", `${vmPath(projectId, vmId)}/revert${createdAt ? only(createdAt) : ""}`, { snapshotId }),
  cancelVMRevert: (projectId: string, vmId: string, createdAt: string) =>
    request<void>("DELETE", `${vmPath(projectId, vmId)}/revert${only(createdAt)}`),

  admin: {
    hosts: (signal?: AbortSignal) => readData<Host[]>("/admin/hosts", signal),
    host: (name: string, signal?: AbortSignal) => readData<HostDetail>(`/admin/hosts/${encodeURIComponent(name)}`, signal),
    hostUsage: (name: string, range: UsageRange, signal?: AbortSignal) =>
      readData<HostUsage>(`/admin/hosts/${encodeURIComponent(name)}/usage?range=${range}`, signal),
    storages: (signal?: AbortSignal) => readData<Storage[]>("/admin/storages", signal),
    storage: (name: string, signal?: AbortSignal) => readData<StorageDetail>(`/admin/storages/${encodeURIComponent(name)}`, signal),
    storageUsage: (name: string, range: StorageRange, signal?: AbortSignal) =>
      readData<StorageUsage>(`/admin/storages/${encodeURIComponent(name)}/usage?range=${range}`, signal),
    moves: (signal?: AbortSignal) => readData<VMMove[]>("/admin/moves", signal),
    // To any host that can take it when host is empty.
    moveVM: (vm: { projectId: string; id: string; createdAt?: string }, host: string, restart: boolean) =>
      request<void>("POST", `/admin/moves/${vm.projectId}/${vm.id}${vm.createdAt ? only(vm.createdAt) : ""}`, { host, restart }),
    cancelMove: (move: VMMove) => request<void>("DELETE", `/admin/moves/${move.projectId}/${move.vmId}${only(move.vmCreatedAt)}`),
    backupStore: (signal?: AbortSignal) => readData<BackupStoreView>("/admin/backup-store", signal),
    machineTypes: (signal?: AbortSignal) => readData<MachineType[]>("/admin/machine-types", signal),
    createMachineType: (machineType: MachineTypeInput) => data<MachineType>("POST", "/admin/machine-types", machineType),
    updateMachineType: (id: string, update: Partial<MachineTypeInput> & { enabled?: boolean }) =>
      data<MachineType>("PATCH", `/admin/machine-types/${id}`, update),
    deleteMachineType: (id: string) => request<void>("DELETE", `/admin/machine-types/${id}`),
    updateCustomMachineType: (settings: CustomMachineTypeSettings) =>
      data<CustomMachineTypeSettings>("PUT", "/admin/machine-types/custom", settings),
    images: (signal?: AbortSignal) => readData<Image[]>("/admin/images", signal),
    createImage: (image: CreateImageRequest) => data<Image>("POST", "/admin/images", image),
    deleteImage: (id: string, createdAt: string) => request<void>("DELETE", `/admin/images/${id}${only(createdAt)}`),
    audit: (filter: AuditFilter, signal?: AbortSignal) => {
      const query = new URLSearchParams();
      for (const [key, value] of Object.entries(filter)) {
        if (value) {
          query.set(key, String(value));
        }
      }
      return readData<{ entries: AuditEntry[]; more: boolean }>(`/admin/audit-logs?${query}`, signal);
    },
    users: (signal?: AbortSignal) => readData<User[]>("/admin/users", signal),
    createUser: (user: { id: string; displayName: string; role: Role; projectIds: string[] }) =>
      data<{ user: User; temporaryPassword: string }>("POST", "/admin/users", user),
    updateUser: (id: string, update: { displayName?: string; role?: Role; disabled?: boolean }) => data<User>("PATCH", `/admin/users/${id}`, update),
    deleteUser: (id: string) => request<void>("DELETE", `/admin/users/${id}`),
    resetPassword: (id: string) => data<{ temporaryPassword: string }>("POST", `/admin/users/${id}/reset-password`),
    projects: (signal?: AbortSignal) => readData<ProjectSummary[]>("/admin/projects", signal),
    project: (id: string, signal?: AbortSignal) => readData<ProjectSummary>(`/admin/projects/${encodeURIComponent(id)}`, signal),
    createProject: (project: { id: string; name: string; description: string }) => data<ProjectSummary>("POST", "/admin/projects", project),
    updateProject: (id: string, update: { name?: string; description?: string; quota?: ProjectAmounts }) => data<ProjectSummary>("PATCH", `/admin/projects/${id}`, update),
    deleteProject: (id: string) => request<void>("DELETE", `/admin/projects/${id}`),
    members: (id: string, signal?: AbortSignal) => readData<ProjectMember[]>(`/admin/projects/${encodeURIComponent(id)}/members`, signal),
    addMembers: (id: string, userIds: string[]) => request<void>("POST", `/admin/projects/${id}/members`, { userIds }),
    removeMember: (id: string, userId: string) => request<void>("DELETE", `/admin/projects/${id}/members/${userId}`),
  },
};

function streamURL(path: string): string {
  const base = new URL(apiBaseUrl || window.location.origin, window.location.origin);
  base.protocol = base.protocol === "https:" ? "wss:" : "ws:";
  base.pathname = `/api/v1${path}`;
  base.search = "";
  base.hash = "";
  return base.toString();
}

export const consoleStreamURL = (projectId: string, vmId: string) => streamURL(`${vmPath(projectId, vmId)}/console/stream`);
export const screenStreamURL = (projectId: string, vmId: string) => streamURL(`${vmPath(projectId, vmId)}/vnc`);
export const containerConsoleURL = (projectId: string, id: string) => streamURL(`${containerPath(projectId, id)}/console/stream`);

// The API closes a console session with this code when another session takes the console over.
export const CONSOLE_REPLACED_CLOSE_CODE = 4001;
// The API closes a container's console with this code when its image has no shell.
export const CONSOLE_NO_SHELL_CLOSE_CODE = 4404;
// The API closes a container's console with this code when nothing in it has long read what was typed.
export const CONSOLE_STUCK_CLOSE_CODE = 4408;
