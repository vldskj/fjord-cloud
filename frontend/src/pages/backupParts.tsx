import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../api";
import type { Backup, BackupStoreView, VirtualMachine, Volume } from "../api";
import { projectPath } from "../app/Layout";
import { isBackupBusy, keys, machineTypeName, useAllMachineTypes, useAllSubnets, useNetworks, useVPCNetworking } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { statusTone, useI18n } from "../i18n";
import type { Language, Messages } from "../i18n";
import { Alert, Badge, Button, Field, Input, Modal, Segmented, Select } from "../ui";
import type { Tone } from "../ui";
import { whyText } from "./failureParts";
import { defaultSnapshotName } from "./snapshotParts";
import { volumeNameError, volumeStatusText } from "./volumeParts";

// shownStatus is a backup's status, with a ready one the last store check did not find shown as missing.
export function shownStatus(backup: Backup): string {
  return backup.status === "Ready" && backup.storeState === "missing" ? "Missing" : backup.status;
}

export function backupStatusText(t: Messages, status: string): string {
  const key = `backupStatus${status}` as keyof Messages;
  return key in t ? t[key] : status;
}

function backupTone(status: string): Tone {
  switch (status) {
    case "Ready":
      return "success";
    case "Queued":
    case "Running":
    case "Cancelling":
    case "Deleting":
      return "info";
    case "Failed":
      return "error";
    case "Missing":
      return "warning";
    default:
      return "neutral";
  }
}

export function BackupStatus({ backup }: { backup: Backup }) {
  const { t } = useI18n();
  const status = shownStatus(backup);
  const text =
    status === "Running" && backup.sizeBytes > 0 && backup.progressBytes
      ? fill(t.backupProgress, { pct: Math.min(99, Math.floor((backup.progressBytes / backup.sizeBytes) * 100)) })
      : backupStatusText(t, status);
  return (
    <Badge tone={backupTone(status)} dot title={whyText(t, backup.statusReason)}>
      {text}
    </Badge>
  );
}

// BackupSource links to the volume a backup was made of, or says it was deleted. Volumes that did not load are
// undefined: then it is only named.
export function BackupSource({
  projectId,
  backup,
  volumes,
  vms,
}: {
  projectId: string;
  backup: Backup;
  volumes?: Volume[];
  vms?: VirtualMachine[];
}) {
  const { t } = useI18n();
  const ofVM = backup.kind === "vm";
  const name = fill(ofVM ? t.backupSourceVM : t.backupSourceVolume, { name: backup.sourceName });
  const sources: Array<{ id: string }> | undefined = ofVM ? vms : volumes;
  if (!sources) {
    return <span>{name}</span>;
  }
  return sources.some((s) => s.id === backup.sourceId) ? (
    <Link to={projectPath(projectId, `${ofVM ? "vms" : "volumes"}/${backup.sourceId}`)}>{name}</Link>
  ) : (
    <span className="muted">{fill(ofVM ? t.backupSourceVMGone : t.backupSourceGone, { name: backup.sourceName })}</span>
  );
}

// BackupDisks names a VM backup's disks in the order it holds them, the root disk first.
export function backupDisksText(t: Messages, backup: Backup): string {
  return (backup.parts ?? [])
    .map((part) =>
      part.kind === "rootdisk"
        ? fill(t.backupDiskRoot, { size: formatBytes(part.sizeBytes) })
        : fill(t.backupDiskVolume, { name: part.name, size: formatBytes(part.sizeBytes) }),
    )
    .join(" · ");
}

export function backupStoredText(backup: Backup): string {
  return backup.storedBytes ? formatBytes(backup.storedBytes) : "—";
}

// BackupStoreAlerts says what about the store a user should know before relying on a backup. The warning that backups
// share the disks' storage is for the list only.
export function BackupStoreAlerts({ store, language, list = false }: { store?: BackupStoreView; language: Language; list?: boolean }) {
  const { t } = useI18n();
  if (!store) {
    return null;
  }
  return (
    <>
      {store.stuck && <Alert tone="error">{fill(t.backupStuck, { since: store.stuckSince ? formatDateTime(store.stuckSince, language) : "—" })}</Alert>}
      {!store.known && <Alert tone="warning">{t.backupStoreUnknown}</Alert>}
      {list && store.known && store.storage === "same" && <Alert tone="warning">{t.backupSameStorage}</Alert>}
    </>
  );
}

// backupBlockReason says why a backup of the volume cannot be taken now, or nothing when it can: it must be
// detached and available.
export function backupBlockReason(t: Messages, volume: Volume): string | undefined {
  if (volume.vmId) {
    return t.backupVolumeAttached;
  }
  return volume.status === "Available" ? undefined : volumeStatusText(t, volume.status);
}

// VMRestoreStatus is a VM's status, or while it is made from a backup, where that is.
export function VMRestoreStatus({ vm }: { vm: VirtualMachine }) {
  const { t, statusText } = useI18n();
  if (!vm.restoreState) {
    return <Badge tone={statusTone(vm.status)} dot>{statusText(vm.status)}</Badge>;
  }
  return (
    <Badge tone={restoreTone(vm.restoreState)} dot title={whyText(t, vm.restoreReason)}>
      {vmRestoreText(t, vm.restoreState)}
    </Badge>
  );
}

export function vmRestoreText(t: Messages, state: string): string {
  switch (state) {
    case "Held":
      return t.volStatusHeld;
    case "Failed":
      return t.statusFailed;
    case "Cancelling":
      return t.backupStatusCancelling;
    default:
      return t.vmStatusRestoring;
  }
}

function restoreTone(state: string): Tone {
  return state === "Held" ? "warning" : state === "Failed" ? "error" : "info";
}

// vmBackupBlockReason says why a backup of the VM cannot be taken now, or nothing when it can: it must be stopped, and
// not still being made from a backup.
export function vmBackupBlockReason(t: Messages, vm: VirtualMachine, status = vm.status): string | undefined {
  if (vm.restoreState) {
    return t.errorVM_RESTORING;
  }
  return status === "Stopped" ? undefined : t.backupVMRunning;
}

// vmBackupWaiting is the backup that holds the VM, waiting or being made, if any: until it ends the VM cannot start.
export function vmBackupWaiting(backups: Backup[] | undefined, vmId: string): Backup | undefined {
  return backups?.find((b) => b.kind === "vm" && b.sourceId === vmId && isBackupBusy(b.status) && b.status !== "Deleting");
}

// volumeBackupWaiting finds the backup that reads a volume now or will: its own, or that of the VM it is attached to.
export function volumeBackupWaiting(backups: Backup[] | undefined, volume: { id: string; vmId?: string }): Backup | undefined {
  const own = backups?.find((b) => b.kind === "volume" && b.sourceId === volume.id && isBackupBusy(b.status) && b.status !== "Deleting");
  return own ?? (volume.vmId ? vmBackupWaiting(backups, volume.vmId) : undefined);
}

// useBackupRefresh reloads what a backup change shows up in.
export function useBackupRefresh(projectId: string) {
  const queryClient = useQueryClient();
  return () => {
    void queryClient.invalidateQueries({ queryKey: keys.backups(projectId) });
    void queryClient.invalidateQueries({ queryKey: keys.volumes(projectId) });
    void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
  };
}

// CreateBackupDialog backs up a volume or a stopped VM: the one given, or one picked from those that can be.
export function CreateBackupDialog({
  projectId,
  volumes,
  volume: givenVolume,
  vms,
  vm: givenVM,
  backups,
  onClose,
}: {
  projectId: string;
  volumes: Volume[];
  volume?: Volume;
  vms?: VirtualMachine[];
  vm?: VirtualMachine;
  backups: Backup[];
  onClose: () => void;
}) {
  const { t, errorText } = useI18n();
  const refresh = useBackupRefresh(projectId);
  const freeVolumes = volumes.filter((v) => !backupBlockReason(t, v));
  const freeVMs = (vms ?? []).filter((vm) => !vmBackupBlockReason(t, vm));
  const given = givenVM ?? givenVolume;
  const [kind, setKind] = useState<"volume" | "vm">(givenVM ? "vm" : givenVolume || !vms || freeVolumes.length > 0 ? "volume" : "vm");
  const firstID = (next: "volume" | "vm") => given?.id ?? (next === "vm" ? freeVMs[0]?.id : freeVolumes[0]?.id) ?? "";
  const [sourceId, setSourceId] = useState(() => firstID(kind));
  const sources: Array<Volume | VirtualMachine> = kind === "vm" ? [...(givenVM ? [givenVM] : []), ...freeVMs] : [...(givenVolume ? [givenVolume] : []), ...freeVolumes];
  const picked = sources.find((s) => s.id === sourceId);
  const [name, setName] = useState(() => (given ? defaultSnapshotName(given.name) : picked ? defaultSnapshotName(picked.name) : ""));
  const pick = (id: string) => {
    const next = sources.find((s) => s.id === id);
    setSourceId(id);
    if (next) {
      setName(defaultSnapshotName(next.name));
    }
  };
  const create = useMutation({
    mutationFn: () => api.createBackup(projectId, kind === "vm" ? { name: name.trim(), vmId: sourceId } : { name: name.trim(), volumeId: sourceId }),
    onSuccess: () => {
      refresh();
      onClose();
    },
    onError: refresh,
  });
  const ahead = backups.filter((b) => isBackupBusy(b.status)).length;
  const estimate = useQuery({
    queryKey: [...keys.backups(projectId), "estimate", kind, sourceId],
    queryFn: ({ signal }) => (kind === "vm" ? api.vmBackupEstimate(projectId, sourceId, signal) : api.backupEstimate(projectId, sourceId, signal)),
    enabled: sourceId !== "",
  });
  const minutes = estimate.data?.seconds ? Math.max(1, Math.ceil(estimate.data.seconds / 60)) : 0;
  const time = minutes >= 60 ? fill(t.backupHours, { h: Math.floor(minutes / 60), m: minutes % 60 }) : fill(t.backupMinutes, { m: minutes });
  const valid = picked !== undefined && name.trim() !== "" && !volumeNameError(t, name);
  const detail = (s: Volume | VirtualMachine) =>
    "rootDiskBytes" in s
      ? fill(t.backupVMDisks, { root: formatBytes(s.rootDiskBytes), n: volumes.filter((v) => v.vmId === s.id).length })
      : formatBytes(s.sizeBytes);
  return (
    <Modal
      title={t.backupCreate}
      onClose={() => !create.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={create.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={!valid} loading={create.isPending} onClick={() => create.mutate()}>
            {t.create}
          </Button>
        </>
      }
    >
      <div className="stack">
        {!given && vms && (
          <Segmented
            label={t.backupSourceKind}
            name="backup-source"
            value={kind}
            onChange={(next) => {
              setKind(next);
              const id = firstID(next);
              setSourceId(id);
              const first = (next === "vm" ? freeVMs : freeVolumes).find((s) => s.id === id);
              setName(first ? defaultSnapshotName(first.name) : "");
            }}
            options={[
              { value: "volume", label: t.backupKindVolume },
              { value: "vm", label: t.backupKindVM },
            ]}
          />
        )}
        <Field label={kind === "vm" ? t.backupVM : t.backupVolume} hint={ahead > 0 ? fill(t.backupQueueAhead, { n: ahead }) : undefined}>
          {(id) =>
            given ? (
              <span id={id}>
                {given.name} <span className="muted">· {detail(given)}</span>
              </span>
            ) : sources.length === 0 ? (
              <span id={id} className="muted">
                {kind === "vm" ? t.backupVMNoneStopped : t.backupVolumeNone}
              </span>
            ) : (
              <Select id={id} value={sourceId} onChange={(event) => pick(event.target.value)}>
                {sources.map((s) => (
                  <option key={s.id} value={s.id}>
                    {s.name} · {detail(s)}
                  </option>
                ))}
              </Select>
            )
          }
        </Field>
        <Field label={t.name} hint={t.volNameHint} error={name.trim() === "" ? undefined : volumeNameError(t, name)}>
          {(id) => <Input id={id} value={name} onChange={(event) => setName(event.target.value)} autoComplete="off" />}
        </Field>
        {picked && (
          <Alert tone={minutes >= 60 ? "warning" : "info"}>
            {kind === "vm"
              ? minutes
                ? fill(t.backupVMLockEstimate, { time })
                : t.backupVMLockNote
              : minutes
                ? fill(t.backupLockEstimate, { time })
                : t.backupLockNote}
          </Alert>
        )}
        {create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
      </div>
    </Modal>
  );
}

// RestoreBackupDialog makes a new volume from a ready backup.
export function RestoreBackupDialog({
  projectId,
  backup,
  onClose,
  onCreated,
}: {
  projectId: string;
  backup: Backup;
  onClose: () => void;
  onCreated: (volume: Volume) => void;
}) {
  const { t, errorText } = useI18n();
  const refresh = useBackupRefresh(projectId);
  const [name, setName] = useState("");
  const create = useMutation({
    mutationFn: () => api.createVolumeFromBackup(projectId, backup.id, { name: name.trim() }),
    onSuccess: (volume) => {
      refresh();
      onCreated(volume);
    },
    onError: refresh,
  });
  const valid = name.trim() !== "" && !volumeNameError(t, name);
  return (
    <Modal
      title={t.backupRestore}
      onClose={() => !create.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={create.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={!valid} loading={create.isPending} onClick={() => create.mutate()}>
            {t.create}
          </Button>
        </>
      }
    >
      <div className="stack">
        <Field label={t.name} hint={t.volNameHint} error={volumeNameError(t, name)}>
          {(id) => <Input id={id} value={name} onChange={(event) => setName(event.target.value)} placeholder={`${backup.sourceName}-restore`} autoComplete="off" />}
        </Field>
        <Field label={t.volSize}>
          {(id) => (
            <span id={id}>
              {formatBytes(backup.sizeBytes)} <span className="muted">· {t.snapRestoreSameSize}</span>
            </span>
          )}
        </Field>
        {create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
      </div>
    </Modal>
  );
}

const unusableSubnet = (status: string) => ["Failed", "Missing", "Unavailable", "Deleting"].includes(status);

// RestoreVMDialog makes a new VM from a ready VM backup: stopped, with new disks the backup line fills. Its machine type
// and disks are the backup's; only its name and subnet are picked. Security groups are the VPC's default, changed later.
export function RestoreVMDialog({
  projectId,
  backup,
  onClose,
  onCreated,
}: {
  projectId: string;
  backup: Backup;
  onClose: () => void;
  onCreated: (vm: VirtualMachine) => void;
}) {
  const { t, errorText } = useI18n();
  const refresh = useBackupRefresh(projectId);
  const machineTypes = useAllMachineTypes();
  const networking = useVPCNetworking();
  const networks = useNetworks(projectId);
  const subnets = useAllSubnets(projectId, networking ? networks.data : undefined);
  const choices = (networks.data ?? []).flatMap((network) =>
    (subnets.byNetwork.get(network.id) ?? []).filter((s) => !unusableSubnet(s.status)).map((subnet) => ({ network, subnet })),
  );
  const [pickedSubnet, setSubnet] = useState<string>();
  const subnetId = pickedSubnet ?? choices.find((c) => c.subnet.id === backup.vm?.subnetId)?.subnet.id ?? choices[0]?.subnet.id ?? "";
  const [name, setName] = useState("");
  const create = useMutation({
    mutationFn: () => api.createVMFromBackup(projectId, backup.id, { name: name.trim(), ...(networking && subnetId ? { subnetId } : {}) }),
    onSuccess: (vm) => {
      refresh();
      onCreated(vm);
    },
    onError: refresh,
  });
  const needsSubnet = networking && choices.length > 0;
  const valid = name.trim() !== "" && !volumeNameError(t, name) && (!needsSubnet || subnetId !== "");
  const typeID = backup.vm?.machineTypeId;
  const typeName = typeID ? machineTypeName({ machineTypeId: typeID }, machineTypes, t) : "";
  return (
    <Modal
      title={t.backupRestoreVM}
      onClose={() => !create.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={create.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={!valid} loading={create.isPending} onClick={() => create.mutate()}>
            {t.create}
          </Button>
        </>
      }
    >
      <div className="stack">
        <Field label={t.name} hint={t.volNameHint} error={volumeNameError(t, name)}>
          {(id) => <Input id={id} value={name} onChange={(event) => setName(event.target.value)} placeholder={`${backup.sourceName}-restore`} autoComplete="off" />}
        </Field>
        <Field label={t.backupMachineType}>
          {(id) => (
            <span id={id}>
              {typeName ? fill(t.backupWhenBackedUp, { name: typeName }) : "—"}
              {backup.vm && (
                <span className="muted">
                  {" "}
                  · {backup.vm.cpu} vCPU · {formatBytes(backup.vm.memoryBytes)}
                </span>
              )}
            </span>
          )}
        </Field>
        {networking && (
          <Field label={t.createSubnetLabel}>
            {(id) =>
              choices.length === 0 ? (
                <span id={id} className="muted">
                  {networks.isLoading || subnets.loading ? t.loading : t.createNoSubnets}
                </span>
              ) : (
                <Select id={id} value={subnetId} onChange={(event) => setSubnet(event.target.value)}>
                  {choices.map(({ network, subnet }) => (
                    <option key={subnet.id} value={subnet.id}>
                      {network.name} / {subnet.name} ({subnet.cidr})
                    </option>
                  ))}
                </Select>
              )
            }
          </Field>
        )}
        <Field label={t.backupDisks}>
          {(id) => (
            <div id={id} className="stack">
              {(backup.parts ?? []).map((part, i) => (
                <div key={i} className="row spread">
                  <span>
                    {part.kind === "rootdisk"
                      ? fill(t.backupDiskRoot, { size: formatBytes(part.sizeBytes) })
                      : fill(t.backupDiskVolume, { name: part.name, size: formatBytes(part.sizeBytes) })}
                  </span>
                  <span className="muted">{t.backupNewDisk}</span>
                </div>
              ))}
            </div>
          )}
        </Field>
        <Alert tone="warning">{t.vmRestoreLoginWarning}</Alert>
        {create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
      </div>
    </Modal>
  );
}
