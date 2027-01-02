import { useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import type { QueryClient } from "@tanstack/react-query";
import { useRef } from "react";
import { api, ApiError } from "../api";
import type { Backup, Container, MachineType, Image, KubernetesCluster, LoadBalancer, Network, Subnet, Snapshot, VirtualMachine, VirtualMachineDetail, Volume } from "../api";
import type { Messages } from "../i18n";

// How often lists that reflect cluster state are refreshed.
export const LIST_REFRESH_MS = 15000;
// Faster refresh while something is changing (VM starting, image importing).
export const BUSY_REFRESH_MS = 4000;

export const keys = {
  projects: ["projects"] as const,
  projectUsage: (projectId: string) => ["project-usage", projectId] as const,
  machineTypes: ["machine-types"] as const,
  allMachineTypes: ["machine-types", "all"] as const,
  customMachineType: ["machine-types", "custom"] as const,
  health: ["health"] as const,
  keyPairs: ["key-pairs"] as const,
  preflight: ["preflight"] as const,
  vms: (projectId: string) => ["vms", projectId] as const,
  vm: (projectId: string, vmId: string) => ["vm", projectId, vmId] as const,
  images: (projectId: string) => ["images", projectId] as const,
  networks: (projectId: string) => ["networks", projectId] as const,
  subnets: (projectId: string, networkId: string) => ["subnets", projectId, networkId] as const,
  securityGroups: (projectId: string) => ["security-groups", projectId] as const,
  securityGroup: (projectId: string, id: string) => ["security-groups", projectId, id] as const,
  floatingIps: (projectId: string) => ["floating-ips", projectId] as const,
  loadBalancers: (projectId: string) => ["load-balancers", projectId] as const,
  loadBalancer: (projectId: string, id: string) => ["load-balancers", projectId, id] as const,
  containers: (projectId: string) => ["containers", projectId] as const,
  container: (projectId: string, id: string) => ["containers", projectId, id] as const,
  kubernetesClusters: (projectId: string) => ["kubernetes-clusters", projectId] as const,
  kubernetesCluster: (projectId: string, id: string) => ["kubernetes-clusters", projectId, id] as const,
  volumes: (projectId: string) => ["volumes", projectId] as const,
  snapshots: (projectId: string) => ["snapshots", projectId] as const,
  backups: (projectId: string) => ["backups", projectId] as const,
  backupStore: ["admin", "backup-store"] as const,
  adminMachineTypes: ["admin", "machine-types"] as const,
  adminImages: ["admin", "images"] as const,
  me: ["me"] as const,
  adminHosts: ["admin", "hosts"] as const,
  adminStorages: ["admin", "storages"] as const,
  adminStorage: (name: string) => ["admin", "storages", name] as const,
  adminHost: (name: string) => ["admin", "hosts", name] as const,
  adminMoves: ["admin", "moves"] as const,
  adminUsers: ["admin", "users"] as const,
  adminAudit: (filter: object) => ["admin", "audit", filter] as const,
  adminProjects: ["admin", "projects"] as const,
  adminProject: (projectId: string) => ["admin", "projects", projectId] as const,
  adminMembers: (projectId: string) => ["admin", "projects", projectId, "members"] as const,
};

const busyVMStatuses = new Set(["Provisioning", "Importing", "Starting", "Stopping", "Reverting", "Deleting"]);

export function isVMBusy(status: string) {
  return busyVMStatuses.has(status);
}

// Right after a stop or restart a VM may still read as running for a moment. Its project's VMs are asked for at the
// busy pace for a short while after one, so "Stopping" and the force stop show without a whole list interval's wait.
const VM_ACTION_SETTLE_MS = 30000;
const vmActionAt = new Map<string, number>();

export function noteVMAction(projectId: string) {
  vmActionAt.set(projectId, Date.now());
}

export function vmActionSettling(projectId: string) {
  return Date.now() - (vmActionAt.get(projectId) ?? -Infinity) < VM_ACTION_SETTLE_MS;
}

// readVM reads a VM for its pages. When the cluster did not answer it keeps what the cluster said before, with stateUnread:
// one slow answer must not cut an open console off. That it was reverting is not kept: the database tells that itself.
export async function readVM(client: QueryClient, projectId: string, vmId: string, signal: AbortSignal): Promise<VirtualMachineDetail> {
  const now = await api.vm(projectId, vmId, signal);
  const before = client.getQueryData<VirtualMachineDetail>(keys.vm(projectId, vmId));
  if (
    !now.stateUnread ||
    now.runtimeStatus !== "Unknown" ||
    !before ||
    before.virtualMachine.createdAt !== now.virtualMachine.createdAt ||
    before.runtimeStatus === "Reverting"
  ) {
    return now;
  }
  return {
    ...before,
    virtualMachine: { ...now.virtualMachine, status: before.virtualMachine.status },
    subnet: now.subnet,
    network: now.network,
    internalName: now.internalName,
    securityGroups: now.securityGroups,
    floatingIp: now.floatingIp,
    stateUnread: true,
  };
}

// keepRead takes the named fields, which only the cluster knows, from the last answer when it did not tell them this time.
async function keepRead<T extends { createdAt: string; status: string; stateUnread?: boolean }>(client: QueryClient, key: readonly unknown[], read: Promise<T>, fields: (keyof T)[]) {
  const now = await read;
  const before = client.getQueryData<T>(key);
  if (!now.stateUnread || now.status !== "Unknown" || !before || before.createdAt !== now.createdAt) {
    return now;
  }
  const kept = { ...now };
  for (const field of fields) {
    kept[field] = before[field];
  }
  return kept;
}

export function useProjects() {
  return useQuery({ queryKey: keys.projects, queryFn: ({ signal }) => api.projects(signal), staleTime: 60000, refetchInterval: untilRead });
}

export function useMachineTypes() {
  return useQuery({ queryKey: keys.machineTypes, queryFn: ({ signal }) => api.machineTypes(signal), staleTime: 30000, refetchInterval: untilRead });
}

// useAllMachineTypes includes hidden machine types: use it to describe existing VMs, and useMachineTypes to create new ones.
export function useAllMachineTypes() {
  return useQuery({ queryKey: keys.allMachineTypes, queryFn: ({ signal }) => api.allMachineTypes(signal), staleTime: 30000, refetchInterval: untilRead });
}

export function useVMs(projectId: string) {
  return useQuery({
    queryKey: keys.vms(projectId),
    queryFn: ({ signal }) => api.vms(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      vmActionSettling(projectId) || (query.state.data ?? []).some((vm: VirtualMachine) => isVMBusy(vm.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

const busyVolumeStatuses = new Set(["Creating", "Attaching", "Detaching", "Reverting", "Restoring"]);

export function isVolumeBusy(status: string) {
  return busyVolumeStatuses.has(status);
}

export function useVolumes(projectId: string) {
  return useQuery({
    queryKey: keys.volumes(projectId),
    queryFn: ({ signal }) => api.volumes(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      (query.state.data ?? []).some((volume: Volume) => isVolumeBusy(volume.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

export function useImages(projectId: string) {
  return useQuery({
    queryKey: keys.images(projectId),
    queryFn: ({ signal }) => api.images(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: (query) =>
      (query.state.data ?? []).some((image: Image) => (image.status === "Importing" || image.status === "Uploading")) ? BUSY_REFRESH_MS : untilRead(query),
  });
}

// untilRead asks again for a list that did not load, where a list that did has no reason to.
export function untilRead(query: { state: { data?: unknown; error: Error | null } }) {
  return query.state.data === undefined && query.state.error && !isLost(query.state.error) ? LIST_REFRESH_MS : false;
}

// whileSettingUp refetches every 5 seconds while kube-ovn is still setting up a VPC or subnet in the list, and
// every 15 while one is Failed, Missing or Deleting: kube-ovn retries failures, and a record is Missing for a moment
// between being saved and being applied. So it does while the cluster did not tell of one.
export function whileSettingUp(query: { state: { data?: { status: string }[]; error: Error | null } }) {
  const statuses = query.state.data?.map((item) => item.status) ?? [];
  if (statuses.includes("Provisioning")) {
    return 5000;
  }
  return ["Failed", "Missing", "Deleting", "Unknown"].some((status) => statuses.includes(status)) ? 15000 : untilRead(query);
}

export function useNetworks(projectId: string) {
  return useQuery({
    queryKey: keys.networks(projectId),
    queryFn: ({ signal }) => api.networks(projectId, signal),
    refetchInterval: whileSettingUp,
    enabled: projectId !== "",
  });
}

// useAllSubnets loads the subnets of every VPC of a project, keyed by VPC ID.
export function useAllSubnets(projectId: string, networks: Network[] | undefined) {
  const results = useQueries({
    queries: (networks ?? []).map((network) => ({
      queryKey: keys.subnets(projectId, network.id),
      queryFn: ({ signal }) => api.subnets(projectId, network.id, signal),
      refetchInterval: whileSettingUp,
    })),
  });
  const byNetwork = new Map<string, Subnet[]>();
  const byId = new Map<string, Subnet>();
  (networks ?? []).forEach((network, index) => {
    const subnets = results[index]?.data ?? [];
    byNetwork.set(network.id, subnets);
    subnets.forEach((subnet) => byId.set(subnet.id, subnet));
  });
  // error is the first failed subnet request; its VPC then shows no subnets, so callers that list subnets say so.
  // missing: some have never loaded, as opposed to only their refresh having failed.
  // waitsFor says whether the VPC a subnet is in, whose ID its own begins with, has yet to say what subnets it has.
  const waitsFor = (subnetId: string) => (networks ?? []).some((network, index) => subnetId.startsWith(`${network.id}-`) && firstLoad(results[index]));
  return { byNetwork, byId, waitsFor, missing: results.some((result) => result.isError && !result.data), loading: results.some((result) => result.isLoading), error: results.find((result) => result.isError)?.error };
}

// useCustomMachineType says whether users may enter a VM size, and up to which size.
export function useCustomMachineType() {
  return useQuery({ queryKey: keys.customMachineType, queryFn: ({ signal }) => api.customMachineType(signal), staleTime: 30000, refetchInterval: untilRead });
}

type Loading = { isLoading: boolean; errorUpdateCount: number };

// firstLoad says whether a list is loading and has not failed yet. One that failed is loading again at every refresh.
export const firstLoad = (list: Loading) => list.isLoading && list.errorUpdateCount === 0;

// nameOr is a name found in a list, else that the list is still loading, else the ID: of something deleted, or in a
// list that did not load. In a sentence the ID stands also while the list loads.
export function nameOr(name: string | undefined, id: string, list: Loading, loading: string) {
  return name ?? (firstLoad(list) ? loading : id);
}

// machineTypeName names a VM's machine type, or says the size was entered.
export function machineTypeName(vm: { machineTypeId?: string }, machineTypes: Loading & { data?: MachineType[] }, t: Messages) {
  const id = vm.machineTypeId;
  return id ? nameOr(machineTypes.data?.find((type) => type.id === id)?.name, id, machineTypes, t.loading) : t.vmCustomSize;
}

// useVPCNetworking says whether this cluster can put VMs in VPCs. Until the API answers it says yes, as the API
// still refuses what it cannot do.
export function useVPCNetworking() {
  return useHealth().data?.vpcNetworking !== false;
}

// usePublicSubnets says whether public subnets can get out on this cluster, on the same terms.
export function usePublicSubnets() {
  return useHealth().data?.publicSubnets !== false;
}

// useFloatingIPsOn says whether floating IPs are set up on this cluster, on the same terms.
export function useFloatingIPsOn() {
  return useHealth().data?.floatingIps !== false;
}

// useKeyPairsOn says whether the API keeps key pairs. An older one does not, and does not say so either.
export function useKeyPairsOn() {
  return useServed("keyPairs");
}

// useMonitoringOn says whether the API keeps what VMs use, on the same terms.
export function useMonitoringOn() {
  return useHealth().data?.monitoring === true;
}

// useKeyPairs is the key pairs of who is logged in, newest first.
export function useKeyPairs() {
  return useQuery({ queryKey: keys.keyPairs, queryFn: ({ signal }) => api.keyPairs(signal), enabled: useKeyPairsOn() === true, staleTime: 30000, refetchInterval: untilRead });
}

export function useSecurityGroups(projectId: string) {
  return useQuery({
    queryKey: keys.securityGroups(projectId),
    queryFn: ({ signal }) => api.securityGroups(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: LIST_REFRESH_MS,
  });
}

export function useFloatingIPs(projectId: string) {
  return useQuery({
    queryKey: keys.floatingIps(projectId),
    queryFn: ({ signal }) => api.floatingIps(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: (query) => ((query.state.data ?? []).some((ip) => ip.status === "Provisioning") ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

export function useLoadBalancers(projectId: string) {
  return useQuery({
    queryKey: keys.loadBalancers(projectId),
    queryFn: ({ signal }) => api.loadBalancers(projectId, signal),
    enabled: projectId !== "",
    refetchInterval: (query) => ((query.state.data ?? []).some((lb) => lb.status !== "Ready" && lb.status !== "Unknown") ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

// neverLoaded says that asking failed and there is nothing from before to show. It stays true while it is asked again,
// so that what says so does not come and go.
export const neverLoaded = (query: { data?: unknown; errorUpdateCount: number }) => query.data === undefined && query.errorUpdateCount > 0;

// useServed says whether this cluster serves something, undefined until the API answers. When that cannot be read it
// says yes: a screen then asks for the thing itself and tells how that went, and the shell tells the rest (Layout).
function useServed(feature: "containers" | "kubernetes" | "snapshots" | "keyPairs" | "backups") {
  const health = useHealth();
  return health.data ? health.data[feature] === true : neverLoaded(health) || undefined;
}

export function useContainersOn() {
  return useServed("containers");
}

const changingContainerStatuses = new Set(["Creating", "Restarting", "Stopping", "Deleting"]);

// stillStopped keeps a container that was read as stopped so while the cluster does not answer. The API then says of
// every one told to stop that it is stopping, which cannot be started.
function stillStopped(now: Container, before: Container | undefined): Container {
  const stopped = now.stateUnread && now.status === "Stopping" && before?.status === "Stopped" && before.createdAt === now.createdAt;
  return stopped ? { ...now, status: "Stopped" } : now;
}

export function useContainers(projectId: string) {
  const client = useQueryClient();
  const queryKey = keys.containers(projectId);
  const on = useContainersOn() === true;
  return useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      const now = await api.containers(projectId, signal);
      const before = client.getQueryData<Container[]>(queryKey);
      return now.map((c) => stillStopped(c, before?.find((b) => b.id === c.id)));
    },
    enabled: projectId !== "" && on,
    refetchInterval: (query) => ((query.state.data ?? []).some((c) => changingContainerStatuses.has(c.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

// isLost says that what was asked for is gone, or no longer the user's to see.
export const isLost = (error: unknown) => error instanceof ApiError && (error.status === 404 || error.status === 403);

// untilLost stops a page about one thing from asking for it on a timer once it is lost: it does not come back, and every
// asking would show the page as loading again. Coming back to the window still asks.
export function untilLost<T>(interval: number | ((query: { state: { data: T | undefined } }) => number)) {
  return (query: { state: { data: T | undefined; error: unknown } }) => (isLost(query.state.error) ? false : typeof interval === "number" ? interval : interval(query));
}

// useContainer refreshes often: a container that ends and starts again changes within seconds.
export function useContainer(projectId: string, id: string) {
  const client = useQueryClient();
  const queryKey = keys.container(projectId, id);
  return useQuery({
    queryKey,
    queryFn: ({ signal }) => {
      const read = api.container(projectId, id, signal).then((now) => stillStopped(now, client.getQueryData<Container>(queryKey)));
      return keepRead(client, queryKey, read, ["status", "reason", "message", "exitCode", "restartCount", "startedAt", "finishedAt"]);
    },
    refetchInterval: untilLost<Container>(BUSY_REFRESH_MS),
  });
}

export function useKubernetesOn() {
  return useServed("kubernetes");
}

export function useKubernetesVersions() {
  return useHealth().data?.kubernetesVersions ?? [];
}

// A cluster also changes while it runs, as workers come and go.
const isKubernetesBusy = (k: KubernetesCluster) =>
  (k.status !== "Running" && k.status !== "Unknown") || k.workers.length !== k.workerCount || k.workers.some((w) => w.status !== "Ready");

// useKubernetesClusters asks also where no new ones can be made: those there are stay.
export function useKubernetesClusters(projectId: string, enabled = true) {
  return useQuery({
    queryKey: keys.kubernetesClusters(projectId),
    queryFn: ({ signal }) => api.kubernetesClusters(projectId, signal),
    enabled: projectId !== "" && enabled,
    refetchInterval: (query) => ((query.state.data ?? []).some(isKubernetesBusy) ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
}

export function useKubernetesCluster(projectId: string, id: string) {
  const client = useQueryClient();
  const queryKey = keys.kubernetesCluster(projectId, id);
  return useQuery({
    queryKey,
    queryFn: ({ signal }) => keepRead(client, queryKey, api.kubernetesCluster(projectId, id, signal), ["status", "runningVersion", "workersWait", "workerCountChange"]),
    refetchInterval: untilLost<KubernetesCluster>((query) => (!query.state.data || isKubernetesBusy(query.state.data) ? BUSY_REFRESH_MS : LIST_REFRESH_MS)),
  });
}

// useLoadBalancer refreshes often: a target's state changes within seconds.
export function useLoadBalancer(projectId: string, id: string) {
  return useQuery({
    queryKey: keys.loadBalancer(projectId, id),
    queryFn: ({ signal }) => api.loadBalancer(projectId, id, signal),
    refetchInterval: untilLost<LoadBalancer>(BUSY_REFRESH_MS),
  });
}

export function useSnapshotsOn() {
  return useServed("snapshots");
}

export function useSnapshots(projectId: string, enabled: boolean | undefined) {
  return useQuery({
    queryKey: keys.snapshots(projectId),
    queryFn: ({ signal }) => api.snapshots(projectId, signal),
    enabled: projectId !== "" && enabled === true,
    refetchInterval: (query) =>
      (query.state.data ?? []).some((s: Snapshot) => s.status === "Creating") ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

// useBackupsOn says whether this cloud has a backup store.
export function useBackupsOn() {
  return useServed("backups");
}

const busyBackupStatuses = new Set(["Queued", "Running", "Cancelling", "Deleting"]);

export function isBackupBusy(status: string) {
  return busyBackupStatuses.has(status);
}

export function useBackups(projectId: string, enabled: boolean | undefined) {
  return useQuery({
    queryKey: keys.backups(projectId),
    queryFn: ({ signal }) => api.backups(projectId, signal),
    enabled: projectId !== "" && enabled === true,
    refetchInterval: (query) => (query.state.data?.data ?? []).some((b: Backup) => isBackupBusy(b.status)) ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
}

// useDiskGrowthOn says whether this cluster's storage lets disks grow; off until the API says so.
export function useDiskGrowthOn() {
  return useHealth().data?.volumeGrowth === true;
}

export function useHealth() {
  return useQuery({ queryKey: keys.health, queryFn: ({ signal }) => api.health(signal), refetchInterval: 30000, retry: 0 });
}

// The API counts as gone after this many misses in a row, and not before this long after it last answered. It is asked
// every 30 seconds: a new version of it, which is up within a minute, passes unseen. Coming back to the tab asks at
// once, so misses alone would add up too fast.
const API_MISSES = 3;
const API_SILENT_MS = 60_000;

// useAPIGone says whether the API does not answer, though it may have before.
export function useAPIGone() {
  const health = useHealth();
  const { dataUpdatedAt: at, errorUpdateCount: misses } = health;
  const answered = useRef({ at, misses });
  if (answered.current.at !== at) {
    answered.current = { at, misses };
  }
  return neverLoaded(health) || (misses - answered.current.misses >= API_MISSES && Date.now() - at >= API_SILENT_MS);
}
