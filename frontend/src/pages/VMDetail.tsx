import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Archive, CircleAlert, ImagePlus, Info, Play, Power, RotateCw, Server, Square, Terminal, Trash2, TriangleAlert } from "lucide-react";
import { useState } from "react";
import { Link, useParams } from "react-router";
import { api } from "../api";
import type { VirtualMachineDetail } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useSession } from "../app/session";
import { useNavigateHere, useTellElsewhere } from "../app/leaving";
import { BUSY_REFRESH_MS, isVMBusy, keys, LIST_REFRESH_MS, machineTypeName, nameOr, noteVMAction, readVM, untilLost, useAllMachineTypes, useBackups, useBackupsOn, useDiskGrowthOn, useFloatingIPs, useFloatingIPsOn, useImages, useMonitoringOn, useSecurityGroups, useSnapshots, useSnapshotsOn, useVolumes, useVPCNetworking, vmActionSettling } from "../app/queries";
import { fill, formatBytes, formatQuantity, formatDateTime, formatRelative } from "../format";
import { statusTone, useI18n } from "../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Segmented, Spinner, Tabs, useConfirm } from "../ui";
import { AttachToThisDialog, FloatingIPStatus, useDetachFloatingIP } from "./floatingIPParts";
import { SecurityGroupsDialog } from "./securityGroupParts";
import { ScreenConsole } from "./screenConsoleLazy";
import { BootLog, SerialConsole } from "./VMConsole";
import { SnapshotsTab } from "./vmSnapshotsTab";
import { MonitoringTab } from "./vmMonitoringTab";
import { isMediaBusy, VolumesTab } from "./vmVolumesTab";
import { MakeImageDialog } from "./makeImageDialog";
import { FailureAlert } from "./failureParts";
import { CreateBackupDialog, useBackupRefresh, vmBackupBlockReason, vmBackupWaiting } from "./backupParts";
import { StaleAlert } from "./listParts";
import { GoingVolumes, KeptSnapshots } from "./vmDeleteParts";
import { hostPath } from "./admin/hostParts";
import { backupHold, growthHold, snapshotHold, WhyNot } from "./holdParts";

const tabValues = ["overview", "network", "volumes", "snapshots", "console", "monitoring", "events"] as const;
type ConsoleView = "screen" | "serial";
type Tab = (typeof tabValues)[number];
type VMAction = "start" | "stop" | "forceStop" | "restart" | "delete";

export function VMDetail() {
  const { t, language, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const { role } = useSession();
  const params = useParams();
  const vmId = params.vmId ?? "";
  // The volumes tab was called disk before volumes existed.
  const tabParam = params.tab === "disk" ? "volumes" : params.tab ?? "";
  const tab: Tab = (tabValues as readonly string[]).includes(tabParam) ? (tabParam as Tab) : "overview";
  const navigate = useNavigateHere();
  const { orTell } = useTellElsewhere();
  const queryClient = useQueryClient();
  const confirm = useConfirm();
  const machineTypes = useAllMachineTypes();
  const images = useImages(projectId);
  const snapshotsOn = useSnapshotsOn();
  const snapshots = useSnapshots(projectId, snapshotsOn);
  const growthOn = useDiskGrowthOn();
  const monitoringOn = useMonitoringOn();
  const [makingImage, setMakingImage] = useState(false);
  const [backingUp, setBackingUp] = useState(false);
  const backupsOn = useBackupsOn();
  const backups = useBackups(projectId, backupsOn);
  const volumes = useVolumes(projectId);
  const backupRefresh = useBackupRefresh(projectId);
  const restore = useMutation({
    mutationFn: (kind: "cancel" | "accept") => (kind === "cancel" ? api.cancelVMRestore(projectId, vmId) : api.acceptVMRestore(projectId, vmId).then(() => undefined)),
    onSettled: () => {
      backupRefresh();
      void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vmId) });
    },
  });
  // Unset until the user picks: VMs installed from an ISO open on the screen, others on the serial console.
  const [pickedConsoleView, setConsoleView] = useState<ConsoleView>();
  const detail = useQuery({
    queryKey: keys.vm(projectId, vmId),
    queryFn: ({ signal }) => readVM(queryClient, projectId, vmId, signal),
    refetchInterval: untilLost<VirtualMachineDetail>((query) =>
      vmActionSettling(projectId) ||
      query.state.data?.moving ||
      query.state.data?.movingRunning ||
      query.state.data?.rootDiskGrowing ||
      isVMBusy(query.state.data?.runtimeStatus ?? "") ||
      isMediaBusy(query.state.data?.media)
        ? BUSY_REFRESH_MS
        : LIST_REFRESH_MS,
    ),
  });

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vmId) });
    void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
  };
  const action = useMutation({
    mutationFn: ({ kind, createdAt, volumeIds }: { kind: VMAction; createdAt: string; volumeIds?: string[] }) => {
      const call = {
        start: api.startVM,
        stop: api.stopVM,
        forceStop: api.forceStopVM,
        restart: api.restartVM,
        delete: (projectId: string, vmId: string, createdAt: string) => api.deleteVM(projectId, vmId, createdAt, volumeIds),
      }[kind];
      const verb = { start: t.vmStart, stop: t.vmStop, forceStop: t.vmForceStop, restart: t.vmRestart, delete: t.delete }[kind];
      return orTell({ noun: t.nounVm, verb, name: detail.data?.virtualMachine.name ?? vmId }, call(projectId, vmId, createdAt));
    },
    onSuccess: (_, { kind }) => {
      if (kind === "delete") {
        void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
        void queryClient.invalidateQueries({ queryKey: keys.volumes(projectId) });
        void queryClient.invalidateQueries({ queryKey: keys.securityGroups(projectId) });
        void queryClient.invalidateQueries({ queryKey: keys.floatingIps(projectId) });
        navigate(projectPath(projectId, "vms"));
        return;
      }
      noteVMAction(projectId);
      refresh();
    },
  });

  if (detail.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const shown = detail.data;
  if (!shown) {
    return (
      <>
        <PageHeader crumbs={[{ label: t.navVMs, to: projectPath(projectId, "vms") }]} title={vmId} />
        <Alert tone="error">{detail.error ? errorText(detail.error) : t.detailNotFound}</Alert>
      </>
    );
  }

  const data = shown;
  const events = data.events ?? [];
  const vm = data.virtualMachine;
  const status = data.runtimeStatus || vm.status;
  const told = (value: string) => value || (status === "Unknown" ? t.statusUnknown : "");
  const running = status === "Running";
  const stopped = status === "Stopped";
  const reverting = status === "Reverting";
  const deleting = status === "Deleting";
  const paused = status === "Paused";
  // The cluster goes on trying to start it.
  const startFailure = status === "Failed" && { CrashLoopBackOff: t.detailStartRetried, ImagePullBackOff: t.detailImageNotPulled }[data.failureReason];
  // A stopping guest still runs, and one that does not shut down is watched from its console, while the API says so.
  const consoleOpen = data.consoleAvailable;
  // A VM made from a backup cannot start until its disks are filled and, if held, kept; while it is being filled it
  // cannot be deleted either, only cancelled.
  const restoreState = vm.restoreState ?? "";
  const filling = restoreState !== "" && restoreState !== "Held" && restoreState !== "Failed";
  const backup = vmBackupWaiting(backups.data?.data, vm.id);
  // The volumes, the CD-ROM drive and the snapshots of a VM that is being deleted, or moved by a restart, stay as they are.
  const going = deleting ? t.errorVM_DELETING : data.moving ? t.holdMoving : undefined;
  // A move that keeps the VM running holds only its disks and its CD-ROM drive.
  const diskMove = data.movingRunning ? t.holdMoving : undefined;
  const held = going ?? backupHold(t, backup, restoreState);
  const attached = (volumes.data ?? []).filter((v) => v.vmId === vm.id);
  const ownSnapshots = (snapshots.data ?? []).filter((s) => s.source === "rootdisk" && s.vmId === vm.id);
  const rootHold = snapshotHold(t, ownSnapshots);
  const diskHold =
    rootHold ?? snapshotHold(t, (snapshots.data ?? []).filter((s) => s.source !== "rootdisk" && attached.some((v) => v.id === s.volumeId)));
  const startBlocked = reverting ? t.errorVM_REVERTING : restoreState ? t.errorVM_RESTORING : backup ? fill(t.vmBackupWaiting, { name: backup.name }) : data.moving ? t.holdMoving : diskHold;
  const restartBlocked = data.moving ? t.holdMoving : data.restarting && !startFailure && !deleting ? t.errorVM_RESTARTING : undefined;
  const deleteBlocked = reverting ? t.errorVM_REVERTING : deleting ? t.errorVM_DELETING : filling ? t.errorVM_RESTORING : (rootHold ?? (restoreState ? undefined : backupHold(t, backup)));
  const imageBlocked = reverting ? t.makeImageReverting : held;
  const backupBlocked = !backups.data
    ? t.loading
    : !backups.data.store.known
      ? t.backupStoreUnknown
      : backup
        ? fill(t.vmBackupWaiting, { name: backup.name })
        : (vmBackupBlockReason(t, vm, status) ?? going ?? diskHold ?? growthHold(t, growthOn, data.rootDiskGrowing, data.rootDiskGrowMessage) ?? attached.map((v) => growthHold(t, growthOn, v.growing, v.growMessage)).find(Boolean));
  // Off at once, for a guest that does not shut down when asked or holds up its deletion. A VM being deleted whose
  // guest is gone already waits only for its disks, which a force stop does nothing for; nor does it for an instance
  // that has ended and is about to go, which KubeVirt refuses to stop.
  const ended = data.vmiPhase === "Succeeded" || data.vmiPhase === "Failed";
  const forceStoppable = !ended && (status === "Stopping" || (deleting && data.vmiPhase !== ""));
  const machineTypeLabel = machineTypeName(vm, machineTypes, t);
  const image = images.data?.find((item) => item.id === vm.imageId);
  const fromIso = image?.format === "iso";
  const nameOf = (id: string) => nameOr(images.data?.find((item) => item.id === id)?.name, id, images, t.loading);
  const imageLabel = fromIso ? fill(t.vmIsoInstall, { name: image.name }) : nameOf(vm.imageId);
  const consoleView: ConsoleView = pickedConsoleView ?? (fromIso ? "screen" : "serial");
  const cdroms = [
    ...(vm.installIsoAttached ? [{ index: 0 as const, name: nameOf(vm.imageId), sizeBytes: image?.virtualSizeBytes }] : []),
    ...(vm.driverIsoImageId
      ? [{ index: 1 as const, name: nameOf(vm.driverIsoImageId), sizeBytes: images.data?.find((item) => item.id === vm.driverIsoImageId)?.virtualSizeBytes }]
      : []),
  ];
  const setTab = (next: Tab) => navigate(projectPath(projectId, `vms/${vmId}${next === "overview" ? "" : `/${next}`}`), { replace: true });

  async function run(kind: VMAction) {
    if (kind === "forceStop") {
      const ok = await confirm({
        title: t.vmForceStopConfirmTitle,
        message: (
          <>
            <p>{fill(t.vmForceStopConfirm, { name: vm.name })}</p>
            <Alert tone="warning">{t.vmForceStopWarning}</Alert>
          </>
        ),
        confirmLabel: t.vmForceStop,
        cancelLabel: t.cancel,
        danger: true,
      });
      if (ok) {
        action.mutate({ kind, createdAt: vm.createdAt });
      }
      return;
    }
    // The volumes to delete with the VM, as they were when the box was checked.
    let going: Map<string, string[]> | undefined;
    if (kind !== "start") {
      const text = fill(kind === "delete" ? t.vmDeleteConfirm : kind === "stop" ? t.vmStopConfirm : t.vmRestartConfirm, {
        names: vm.name,
        name: vm.name,
      });
      const ok = await confirm({
        title: kind === "delete" ? t.vmDeleteConfirmTitle : kind === "stop" ? t.vmStopConfirmTitle : t.vmRestartConfirmTitle,
        message:
          kind === "delete" ? (
            <div className="stack">
              <p style={{ margin: 0 }}>{text}</p>
              <GoingVolumes projectId={projectId} vms={[vm]} onChange={(next) => (going = next)} />
              <KeptSnapshots projectId={projectId} vms={[vm]} />
            </div>
          ) : (
            text
          ),
        confirmLabel: kind === "delete" ? t.vmDelete : kind === "stop" ? t.vmStop : t.vmRestart,
        cancelLabel: t.cancel,
        danger: kind !== "restart",
      });
      if (!ok) {
        return;
      }
    }
    action.mutate({ kind, createdAt: vm.createdAt, volumeIds: going?.get(vm.id) });
  }

  async function onRestore(kind: "cancel" | "accept") {
    const ok = await confirm({
      title: kind === "cancel" ? t.volRestoreCancel : t.volRestoreKeep,
      message: `${vm.name} — ${kind === "cancel" ? t.vmRestoreCancelMessage : t.vmKeepMessage}`,
      confirmLabel: kind === "cancel" ? t.volRestoreCancel : t.volRestoreKeep,
      cancelLabel: t.cancel,
      danger: kind === "cancel",
    });
    if (ok) {
      restore.mutate(kind);
    }
  }

  const subnetLabel = data.subnet
    ? `${data.subnet.name} · ${data.subnet.cidr} · ${data.subnet.type === "public" ? t.detailSubnetPublic : t.detailSubnetPrivate}`
    : "";
  const networkLabel = data.network ? `${data.network.name} / ${data.subnet?.name ?? "?"}` : t.vmDefaultNetwork;

  return (
    <>
      <PageHeader
        crumbs={[
          { label: projectName, to: projectPath(projectId) },
          { label: t.navVMs, to: projectPath(projectId, "vms") },
          { label: vm.name },
        ]}
        title={
          <span className="row">
            <Server size={22} aria-hidden /> {vm.name}
          </span>
        }
        badge={
          <Badge tone={statusTone(status)} dot>
            {statusText(status)}
          </Badge>
        }
        subtitle={<span className="mono">{vm.id}</span>}
        actions={
          <>
            <Button variant="primary" icon={Terminal} disabled={!consoleOpen} title={paused ? t.vmConsolePaused : undefined} onClick={() => setTab("console")}>
              {t.vmConsole}
            </Button>
            {stopped || reverting ? (
              <Button
                icon={Play}
                disabled={Boolean(startBlocked)}
                title={startBlocked}
                loading={action.isPending && action.variables?.kind === "start"}
                onClick={() => run("start")}
              >
                {t.vmStart}
              </Button>
            ) : status === "Stopping" && ended ? null : forceStoppable ? (
              <Button variant="danger" icon={Power} loading={action.isPending && action.variables?.kind === "forceStop"} onClick={() => run("forceStop")}>
                {t.vmForceStop}
              </Button>
            ) : (
              <Button
                icon={Square}
                disabled={deleting}
                title={deleting ? t.errorVM_DELETING : undefined}
                loading={action.isPending && action.variables?.kind === "stop"}
                onClick={() => run("stop")}
              >
                {t.vmStop}
              </Button>
            )}
            <Button icon={RotateCw} disabled={!running || Boolean(restartBlocked)} title={restartBlocked} loading={action.isPending && action.variables?.kind === "restart"} onClick={() => run("restart")}>
              {t.vmRestart}
            </Button>
            {backupsOn && (
              <Button icon={Archive} disabled={Boolean(backupBlocked)} title={backupBlocked} onClick={() => setBackingUp(true)}>
                {t.backupCreate}
              </Button>
            )}
            {snapshotsOn && (
              <Button
                icon={ImagePlus}
                disabled={Boolean(imageBlocked)}
                title={imageBlocked}
                onClick={() => setMakingImage(true)}
              >
                {t.makeImage}
              </Button>
            )}
            <Button
              variant="danger"
              icon={Trash2}
              disabled={Boolean(deleteBlocked)}
              title={deleteBlocked}
              loading={action.isPending && action.variables?.kind === "delete"}
              onClick={() => run("delete")}
            >
              {t.vmDelete}
            </Button>
          </>
        }
      />
      {!data.moving && (
        <WhyNot
          actions={[
            { label: t.vmStart, reason: stopped && startBlocked === diskHold ? diskHold : undefined },
            { label: t.vmDelete, reason: reverting || deleting || filling ? undefined : deleteBlocked },
          ]}
        />
      )}
      <StaleAlert query={detail} />
      {data.stateUnread && <Alert tone="warning" title={t.loadStale} />}
      {data.moving && <Alert tone="info">{t.vmMoving}</Alert>}
      {data.movingRunning && <Alert tone="info">{t.vmMovingRunning}</Alert>}
      {backingUp && (
        <CreateBackupDialog
          projectId={projectId}
          volumes={volumes.data ?? []}
          vms={[vm]}
          vm={vm}
          backups={backups.data?.data ?? []}
          onClose={() => setBackingUp(false)}
        />
      )}
      {backup && stopped && (
        <Alert tone="info">
          {fill(t.vmBackupWaiting, { name: backup.name })} <Link to={projectPath(projectId, `backups/${backup.id}`)}>{t.backupCancel}</Link>
        </Alert>
      )}
      {filling && (
        <Alert
          tone="info"
          title={restoreState === "Cancelling" ? t.backupStatusCancelling : t.vmRestoringTitle}
          action={
            restoreState !== "Cancelling" && (
              <Button size="sm" variant="danger" loading={restore.isPending} onClick={() => void onRestore("cancel")}>
                {t.volRestoreCancel}
              </Button>
            )
          }
        >
          {t.vmRestoringMessage}
        </Alert>
      )}
      {restoreState === "Held" && (
        <FailureAlert
          tone="warning"
          title={t.volHeldTitle}
          reason={vm.restoreReason}
          message={vm.restoreError}
          action={
            <Button size="sm" loading={restore.isPending} onClick={() => void onRestore("accept")}>
              {t.volRestoreKeep}
            </Button>
          }
        />
      )}
      {restoreState === "Failed" && (
        <FailureAlert tone="error" title={t.vmRestoreFailedTitle} reason={vm.restoreReason} message={vm.restoreError} />
      )}
      {restore.isError && <Alert tone="error">{errorText(restore.error)}</Alert>}
      {makingImage && <MakeImageDialog projectId={projectId} vm={{ ...vm, status }} onClose={() => setMakingImage(false)} />}
      {action.isError && <Alert tone="error">{errorText(action.error)}</Alert>}
      {vm.revertError && !reverting && (
        <FailureAlert tone="warning" title={t.revertFailedTitle} reason={vm.revertReason} message={vm.revertError} />
      )}
      {paused && (
        <Alert tone={data.pauseReason === "IOError" ? "error" : "warning"}>
          {data.pauseReason === "IOError" ? t.vmPausedIOError : data.pauseReason === "User" ? t.vmPausedUser : t.vmPausedOther}
        </Alert>
      )}
      {data.failedDisk && (
        <Alert tone="error" title={t.detailFailure}>
          {data.failedDisk.kind === "volume"
            ? fill(t.detailFailedVolume, { name: data.failedDisk.name ?? "" })
            : { root: t.detailFailedRoot, media: t.detailFailedMedia, installIso: t.detailFailedCdrom, driverIso: t.detailFailedCdrom }[data.failedDisk.kind]}
        </Alert>
      )}
      {!data.failedDisk && startFailure && (
        <Alert tone="error" title={t.detailFailure}>
          {startFailure}
        </Alert>
      )}
      {!data.failedDisk && !startFailure && (data.failureReason || data.failureMessage) && (
        <Alert tone="error" title={t.detailFailure}>
          {data.failureReason && <strong className="mono">{data.failureReason}</strong>}{" "}
          {data.failureReason === "FailedBackendStorageCreate" ? t.detailNoVMStateStorage : data.failureMessage}
        </Alert>
      )}
      <Tabs
        label={vm.name}
        value={tab}
        onChange={setTab}
        tabs={[
          { value: "overview", label: t.detailTabOverview },
          { value: "network", label: t.detailTabNetwork },
          { value: "volumes", label: t.detailTabVolumes },
          ...(snapshotsOn ? [{ value: "snapshots" as const, label: t.detailTabSnapshots }] : []),
          { value: "console", label: t.detailTabConsole },
          ...(monitoringOn ? [{ value: "monitoring" as const, label: t.detailTabMonitoring }] : []),
          { value: "events", label: `${t.detailTabEvents}${events.length ? ` (${events.length})` : ""}` },
        ]}
      />

      {tab === "overview" && (
        <div className="grid-2">
          <Card title={t.detailEssentials}>
            <DescriptionList
              items={[
                { label: t.status, value: statusText(status) },
                { label: t.detailImage, value: imageLabel },
                {
                  label: t.detailMachineType,
                  value: fill(t.detailMachineTypeValue, { name: machineTypeLabel, cpu: vm.cpu, mem: formatBytes(vm.memoryBytes) }),
                },
                ...(vm.keyPairName
                  ? [{ label: t.createSshHow, value: <>{vm.keyPairName} <span className="mono muted">{vm.keyPairFingerprint}</span></> }]
                  : []),
                { label: t.created, value: `${formatDateTime(vm.createdAt, language)} (${formatRelative(vm.createdAt, language)})` },
              ]}
            />
          </Card>
          <Card title={t.detailTabNetwork}>
            <DescriptionList
              items={[
                { label: t.detailProject, value: projectName },
                { label: t.vmNetwork, value: networkLabel },
                { label: t.detailIp, value: told(data.vmiIp) },
                ...(data.network
                  ? [
                      { label: t.kindFloatingIp, value: data.floatingIp?.address },
                      { label: t.navSecurityGroups, value: (data.securityGroups ?? []).map((group) => group.name).join(", ") || t.sgNone },
                    ]
                  : []),
                // Members are not told of hosts.
                ...(role === "admin"
                  ? [{ label: t.host, value: data.nodeName ? <Link to={hostPath(data.nodeName)}>{data.nodeName}</Link> : told("") }]
                  : []),
              ]}
            />
          </Card>
        </div>
      )}

      {tab === "network" && <NetworkTab projectId={projectId} data={data} subnetLabel={subnetLabel} />}

      {tab === "volumes" && (
        <VolumesTab
          projectId={projectId}
          vm={vm}
          rootSize={formatQuantity(data.pvcCapacity) || formatBytes(vm.rootDiskBytes)}
          rootGrowing={Boolean(data.rootDiskGrowing)}
          rootGrowMessage={data.rootDiskGrowMessage}
          volumesBlocked={held ?? diskMove}
          driveBlocked={going ?? diskMove}
          rootBusy={
            reverting
              ? t.errorVM_REVERTING
              : deleting
                ? t.errorVM_DELETING
                : data.moving || data.movingRunning
                  ? t.errorVM_MOVING
                  : restoreState
                    ? t.growRestoring
                    : backup
                      ? fill(t.growBackupWaiting, { name: backup.name })
                      : undefined
          }
          onRootGrown={refresh}
          imageName={nameOf(vm.imageId)}
          fromIso={fromIso}
          cdroms={cdroms}
          media={data.media}
          stopped={stopped}
          rootImport={data.dataVolumePhase && data.dataVolumePhase !== "Succeeded" ? [data.dataVolumePhase, data.dataVolumeStatus].filter(Boolean).join(" · ") : ""}
        />
      )}

      {tab === "snapshots" && snapshotsOn && <SnapshotsTab projectId={projectId} vm={vm} status={status} hold={held} />}

      {tab === "console" && (
        <div className="stack">
          <div>
            <Segmented<ConsoleView>
              name="console-view"
              label={t.detailTabConsole}
              value={consoleView}
              onChange={setConsoleView}
              options={[
                { value: "screen", label: t.consoleViewScreen },
                { value: "serial", label: t.consoleViewSerial },
              ]}
            />
          </div>
          {consoleView === "screen" ? (
            <ScreenConsole projectId={projectId} vmId={vmId} running={consoleOpen} />
          ) : (
            <>
              <SerialConsole
                projectId={projectId}
                vmId={vmId}
                running={consoleOpen}
                onShowBootLog={() => document.getElementById("boot-log")?.scrollIntoView({ behavior: "smooth" })}
              />
              <div id="boot-log">
                <BootLog projectId={projectId} vmId={vmId} running={consoleOpen || paused} />
              </div>
            </>
          )}
        </div>
      )}

      {tab === "monitoring" && monitoringOn && <MonitoringTab projectId={projectId} vm={vm} />}

      {tab === "events" && (
        <Card title={t.detailTabEvents} flush>
          {events.length === 0 ? (
            <Empty title={status === "Unknown" || (data.stateUnread && !data.events) ? t.loadFailed : t.detailNoEvents} />
          ) : (
            <ul className="events">
              {events.map((event, index) => {
                const Icon = event.type === "Warning" ? TriangleAlert : event.type === "Error" ? CircleAlert : Info;
                const color = event.type === "Normal" ? "var(--c-text-3)" : "var(--c-warning)";
                return (
                  <li key={`${event.reason}-${index}`}>
                    <Icon size={18} color={color} aria-hidden />
                    <div className="cell-main">
                      <strong>{event.reason}</strong>
                      <span className="event-message">{event.message}</span>
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </Card>
      )}
    </>
  );
}

function NetworkTab({ projectId, data, subnetLabel }: { projectId: string; data: VirtualMachineDetail; subnetLabel: string }) {
  const { t, errorText } = useI18n();
  const networking = useVPCNetworking();
  const floatingIpsOn = useFloatingIPsOn();
  const groups = useSecurityGroups(projectId);
  const ips = useFloatingIPs(projectId);
  const { ask, detach } = useDetachFloatingIP(projectId);
  const queryClient = useQueryClient();
  const [dialog, setDialog] = useState<"groups" | "floatingIp">();
  const [seenAt, setSeenAt] = useState(""); // when the VM was made, as it was when the dialog was opened
  const { network, subnet, floatingIp, virtualMachine: vm } = data;
  const unknown = data.runtimeStatus === "Unknown";
  const address = data.vmiIp || (unknown ? t.statusUnknown : "");
  if (!network) {
    return (
      <Card title={t.detailTabNetwork}>
        <DescriptionList
          items={[
            { label: t.detailVpc, value: t.vmDefaultNetwork },
            { label: t.detailIp, value: address },
            { label: t.detailEgress, value: t.detailEgressPod },
          ]}
        />
      </Card>
    );
  }
  const attached = data.securityGroups ?? [];
  const vpcGroups = (groups.data ?? []).filter((group) => group.networkId === network.id);
  const ipStatus = ips.data?.find((ip) => ip.id === floatingIp?.id)?.status;
  // Why a floating IP cannot be attached now, if so.
  const blocked = !floatingIpsOn ? t.fipOff : subnet?.type !== "public" ? t.fipNeedsPublic : !data.vmiIp ? (unknown ? t.loadStale : t.errorTARGET_ADDRESS_UNKNOWN) : undefined;
  return (
    <>
      {detach.isError && <Alert tone="error">{errorText(detach.error)}</Alert>}
      <Card
        title={t.detailTabNetwork}
        actions={
          <>
            <Button
              disabled={!networking || !groups.isSuccess}
              title={networking ? undefined : t.networkingOffTitle}
              onClick={() => {
                setSeenAt(vm.createdAt);
                setDialog("groups");
              }}
            >
              {t.sgChange}
            </Button>
            {floatingIp ? (
              <Button loading={detach.isPending} onClick={() => ask(floatingIp, vm.name)}>
                {t.fipDetachTitle}
              </Button>
            ) : (
              <Button disabled={blocked !== undefined} title={blocked} onClick={() => setDialog("floatingIp")}>
                {fill(t.fipAttachTitle, { address: t.nounFloatingIp })}
              </Button>
            )}
          </>
        }
      >
        <DescriptionList
          items={[
            { label: t.detailVpc, value: `${network.name}${network.cidr ? ` (${network.cidr})` : ""}` },
            { label: t.detailSubnet, value: subnetLabel },
            { label: t.detailGateway, value: subnet?.gateway ?? "" },
            { label: t.detailIp, value: address },
            { label: t.detailInternalName, value: data.internalName && <span className="mono">{data.internalName}</span> },
            {
              label: t.kindFloatingIp,
              value: floatingIp && (
                <span className="row">
                  <span className="mono">{floatingIp.address}</span>
                  {ipStatus && <FloatingIPStatus status={ipStatus} />}
                </span>
              ),
            },
            {
              label: t.navSecurityGroups,
              value:
                attached.length === 0
                  ? t.sgNone
                  : attached.map((group, index) => (
                      <span key={group.id}>
                        {index > 0 && ", "}
                        <Link to={projectPath(projectId, `security-groups/${group.id}`)}>{group.name}</Link>
                      </span>
                    )),
            },
            { label: t.detailEgress, value: subnet?.type === "public" ? t.detailEgressPublic : t.detailEgressPrivate },
          ]}
        />
      </Card>
      {dialog === "groups" && (
        <SecurityGroupsDialog
          groups={vpcGroups}
          current={attached.map((group) => group.id)}
          save={(ids) => api.setVMSecurityGroups(projectId, vm.id, ids, seenAt)}
          onSaved={() => {
            void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) });
            void queryClient.invalidateQueries({ queryKey: keys.securityGroups(projectId) });
          }}
          onClose={() => setDialog(undefined)}
        />
      )}
      {dialog === "floatingIp" && <AttachToThisDialog projectId={projectId} target={{ type: "vm", id: vm.id }} vm={vm} onClose={() => setDialog(undefined)} />}
    </>
  );
}
