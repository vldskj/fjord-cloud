import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../api";
import type { Backup, BackupStoreView, Volume } from "../api";
import { projectPath } from "../app/Layout";
import { isBackupBusy, keys } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import type { Language, Messages } from "../i18n";
import { Alert, Badge, Button, Field, Input, Modal, Select } from "../ui";
import type { Tone } from "../ui";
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
    <Badge tone={backupTone(status)} dot title={backup.statusMessage}>
      {text}
    </Badge>
  );
}

// BackupSource links to the volume a backup was made of, or says it was deleted. Volumes that did not load are
// undefined: then it is only named.
export function BackupSource({ projectId, backup, volumes }: { projectId: string; backup: Backup; volumes?: Volume[] }) {
  const { t } = useI18n();
  const name = fill(t.backupSourceVolume, { name: backup.sourceName });
  if (!volumes) {
    return <span>{name}</span>;
  }
  return volumes.some((v) => v.id === backup.sourceId) ? (
    <Link to={projectPath(projectId, `volumes/${backup.sourceId}`)}>{name}</Link>
  ) : (
    <span className="muted">{fill(t.backupSourceGone, { name: backup.sourceName })}</span>
  );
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

// useBackupRefresh reloads what a backup change shows up in.
export function useBackupRefresh(projectId: string) {
  const queryClient = useQueryClient();
  return () => {
    void queryClient.invalidateQueries({ queryKey: keys.backups(projectId) });
    void queryClient.invalidateQueries({ queryKey: keys.volumes(projectId) });
  };
}

// CreateBackupDialog backs up a volume: the one given, or one picked from those that can be.
export function CreateBackupDialog({
  projectId,
  volumes,
  volume: given,
  backups,
  onClose,
}: {
  projectId: string;
  volumes: Volume[];
  volume?: Volume;
  backups: Backup[];
  onClose: () => void;
}) {
  const { t, errorText } = useI18n();
  const refresh = useBackupRefresh(projectId);
  const free = volumes.filter((v) => !backupBlockReason(t, v));
  const [volumeId, setVolumeId] = useState(given?.id ?? free[0]?.id ?? "");
  const picked = volumes.find((v) => v.id === volumeId);
  const [name, setName] = useState(() => (picked ? defaultSnapshotName(picked.name) : ""));
  const create = useMutation({
    mutationFn: () => api.createBackup(projectId, { name: name.trim(), volumeId }),
    onSuccess: () => {
      refresh();
      onClose();
    },
    onError: refresh,
  });
  const ahead = backups.filter((b) => isBackupBusy(b.status)).length;
  const estimate = useQuery({
    queryKey: [...keys.backups(projectId), "estimate", volumeId],
    queryFn: ({ signal }) => api.backupEstimate(projectId, volumeId, signal),
    enabled: volumeId !== "",
  });
  const minutes = estimate.data?.seconds ? Math.max(1, Math.ceil(estimate.data.seconds / 60)) : 0;
  const valid = picked !== undefined && name.trim() !== "" && !volumeNameError(t, name);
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
        <Field label={t.backupVolume} hint={ahead > 0 ? fill(t.backupQueueAhead, { n: ahead }) : undefined}>
          {(id) =>
            given ? (
              <span id={id}>
                {given.name} <span className="muted">· {formatBytes(given.sizeBytes)}</span>
              </span>
            ) : free.length === 0 ? (
              <span id={id} className="muted">
                {t.backupVolumeNone}
              </span>
            ) : (
              <Select
                id={id}
                value={volumeId}
                onChange={(event) => {
                  const next = volumes.find((v) => v.id === event.target.value);
                  setVolumeId(event.target.value);
                  if (next) {
                    setName(defaultSnapshotName(next.name));
                  }
                }}
              >
                {free.map((v) => (
                  <option key={v.id} value={v.id}>
                    {v.name} · {formatBytes(v.sizeBytes)}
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
            {minutes ? fill(t.backupLockEstimate, { time: minutes >= 60 ? fill(t.backupHours, { h: Math.floor(minutes / 60), m: minutes % 60 }) : fill(t.backupMinutes, { m: minutes }) }) : t.backupLockNote}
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
