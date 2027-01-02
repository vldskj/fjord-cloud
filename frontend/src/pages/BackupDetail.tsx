import { useMutation, useQuery } from "@tanstack/react-query";
import { Archive, Plus, Trash2, X } from "lucide-react";
import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router";
import { api } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { BUSY_REFRESH_MS, isBackupBusy, keys, LIST_REFRESH_MS, machineTypeName, untilLost, useAllMachineTypes, useBackups, useVMs, useVolumes } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import type { Messages } from "../i18n";
import {
  backupDisksText,
  BackupSource,
  BackupStatus,
  backupStatusText,
  BackupStoreAlerts,
  backupStoredText,
  RestoreBackupDialog,
  RestoreVMDialog,
  shownStatus,
  useBackupRefresh,
  VMRestoreStatus,
} from "./backupParts";
import { FailureAlert } from "./failureParts";
import { VolumeStatus } from "./volumeParts";
import { Alert, Button, Card, DescriptionList, Empty, PageHeader, Spinner, useConfirm } from "../ui";
import { StaleAlert } from "./listParts";

// took is how long a backup took to copy, as in "1시간 32분".
function took(t: Messages, startedAt?: string, finishedAt?: string): string {
  if (!startedAt || !finishedAt) {
    return "—";
  }
  const minutes = Math.max(0, Math.round((Date.parse(finishedAt) - Date.parse(startedAt)) / 60000));
  return minutes < 60 ? fill(t.backupMinutes, { m: minutes }) : fill(t.backupHours, { h: Math.floor(minutes / 60), m: minutes % 60 });
}

export function BackupDetail() {
  const { t, language, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const backupId = useParams().backupId ?? "";
  const navigate = useNavigate();
  const confirm = useConfirm();
  const refresh = useBackupRefresh(projectId);
  const volumes = useVolumes(projectId);
  const vms = useVMs(projectId);
  const machineTypes = useAllMachineTypes();
  const list = useBackups(projectId, true);
  const [restoring, setRestoring] = useState(false);
  const detail = useQuery({
    queryKey: [...keys.backups(projectId), backupId],
    queryFn: ({ signal }) => api.backup(projectId, backupId, signal),
    refetchInterval: untilLost<Awaited<ReturnType<typeof api.backup>>>((query) => (isBackupBusy(query.state.data?.data.status ?? "") ? BUSY_REFRESH_MS : LIST_REFRESH_MS)),
  });
  const remove = useMutation({
    mutationFn: () => api.deleteBackup(projectId, backupId),
    onSuccess: () => {
      refresh();
      navigate(projectPath(projectId, "backups"));
    },
  });

  const crumbs = [
    { label: projectName, to: projectPath(projectId) },
    { label: t.navBackups, to: projectPath(projectId, "backups") },
  ];
  if (detail.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const shown = detail.data;
  if (!shown) {
    return (
      <>
        <PageHeader crumbs={crumbs} title={backupId} />
        <Alert tone="error">{detail.error ? errorText(detail.error) : t.detailNotFound}</Alert>
      </>
    );
  }
  const backup = shown.data;
  const ofVM = backup.kind === "vm";
  // A VM's backup makes VMs; the volumes they come with are theirs and are listed on them.
  const made = ofVM ? [] : shown.volumes ?? [];
  const madeVMs = ofVM ? (vms.data ?? []).filter((vm) => vm.sourceBackupId === backup.id) : [];
  const store = list.data?.store;
  const waiting = backup.status === "Queued" || backup.status === "Running";
  // A volume still tied to its backup, being made, failed or held, keeps it: the API names them, and so does this.
  const holding = [...made, ...madeVMs].filter((v) => v.restoreState).map((v) => v.name);
  const ready = shownStatus(backup) === "Ready";
  const deleteBlocked =
    holding.length > 0
      ? `${t.backupHeldBy}: ${holding.join(", ")}`
      : (backup.status === "Ready" || backup.status === "Failed") && store && !store.known
        ? t.errorBACKUP_STORE_UNKNOWN
        : undefined;

  async function onRemove() {
    const ok = await confirm({
      title: waiting ? t.backupCancel : fill(t.bulkDeleteTitle, { noun: t.nounBackup, verb: t.delete }),
      message: `${backup.name} — ${waiting ? t.backupCancelMessage : t.backupDeleteMessage}`,
      confirmLabel: waiting ? t.backupCancel : t.delete,
      cancelLabel: t.cancel,
      danger: true,
    });
    if (ok) {
      remove.mutate();
    }
  }

  return (
    <>
      <PageHeader
        crumbs={[...crumbs, { label: backup.name }]}
        title={
          <span className="row">
            <Archive size={22} aria-hidden /> {backup.name}
          </span>
        }
        badge={<BackupStatus backup={backup} />}
        subtitle={<span className="mono">{backup.id}</span>}
        actions={
          waiting ? (
            <Button variant="danger" icon={X} loading={remove.isPending} onClick={onRemove}>
              {t.backupCancel}
            </Button>
          ) : (
            <>
              <Button variant="primary" icon={Plus} disabled={!ready} onClick={() => setRestoring(true)}>
                {ofVM ? t.backupRestoreVM : t.backupRestore}
              </Button>
              <Button
                variant="danger"
                icon={Trash2}
                disabled={Boolean(deleteBlocked) || isBackupBusy(backup.status)}
                title={deleteBlocked}
                loading={remove.isPending}
                onClick={onRemove}
              >
                {t.delete}
              </Button>
            </>
          )
        }
      />
      <BackupStoreAlerts store={store} language={language} />
      <StaleAlert query={detail} />
      {deleteBlocked && !waiting && (
        <p className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>
          {t.delete}: {deleteBlocked}
        </p>
      )}
      {remove.isError && <Alert tone="error">{errorText(remove.error)}</Alert>}
      {(backup.status === "Failed" || (backup.status === "Deleting" && backup.statusMessage)) && (
        <FailureAlert
          tone="error"
          title={backup.status === "Deleting" ? t.backupDeleteFailedTitle : t.backupFailedTitle}
          reason={backup.statusReason}
          message={backup.statusMessage}
        />
      )}
      <Card title={t.backupInfo}>
        <DescriptionList
          items={[
            { label: t.status, value: backupStatusText(t, shownStatus(backup)) },
            { label: t.backupSource, value: <BackupSource projectId={projectId} backup={backup} volumes={volumes.data} vms={vms.data} /> },
            ...(ofVM && backup.vm
              ? [
                  {
                    label: t.backupMachineType,
                    value: fill(t.backupWhenBackedUp, {
                      name: backup.vm.machineTypeId
                        ? machineTypeName(backup.vm, machineTypes, t)
                        : `${backup.vm.cpu} vCPU · ${formatBytes(backup.vm.memoryBytes)}`,
                    }),
                  },
                  { label: t.backupDisks, value: backupDisksText(t, backup) },
                ]
              : []),
            { label: t.volSize, value: formatBytes(backup.sizeBytes) },
            { label: t.snapStored, value: backupStoredText(backup) },
            { label: t.backupDuration, value: took(t, backup.startedAt, backup.finishedAt) },
            { label: t.created, value: formatDateTime(backup.createdAt, language) },
            { label: "ID", value: <span className="mono">{backup.id}</span> },
          ]}
        />
      </Card>
      {ofVM ? (
        <Card title={`${t.backupMadeVMs} (${madeVMs.length})`} flush>
          {madeVMs.length === 0 ? (
            <p className="muted" style={{ margin: 0, padding: 16 }}>
              {t.backupNoVolumes}
            </p>
          ) : (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th>{t.name}</th>
                    <th>{t.status}</th>
                    <th>{t.created}</th>
                  </tr>
                </thead>
                <tbody>
                  {madeVMs.map((vm) => (
                    <tr key={vm.id}>
                      <td>
                        <Link to={projectPath(projectId, `vms/${vm.id}`)}>{vm.name}</Link>
                      </td>
                      <td>
                        <VMRestoreStatus vm={vm} />
                      </td>
                      <td className="muted">{formatDateTime(vm.createdAt, language)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      ) : (
      <Card title={`${t.backupMadeVolumes} (${made.length})`} flush>
        {made.length === 0 ? (
          <p className="muted" style={{ margin: 0, padding: 16 }}>
            {t.backupNoVolumes}
          </p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th>{t.created}</th>
                </tr>
              </thead>
              <tbody>
                {made.map((v) => (
                  <tr key={v.id}>
                    <td>
                      <Link to={projectPath(projectId, `volumes/${v.id}`)}>{v.name}</Link>
                    </td>
                    <td>
                      <VolumeStatus volume={v} />
                    </td>
                    <td className="muted">{formatDateTime(v.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      )}

      {restoring && ofVM && (
        <RestoreVMDialog projectId={projectId} backup={backup} onClose={() => setRestoring(false)} onCreated={(vm) => navigate(projectPath(projectId, `vms/${vm.id}`))} />
      )}
      {restoring && !ofVM && (
        <RestoreBackupDialog
          projectId={projectId}
          backup={backup}
          onClose={() => setRestoring(false)}
          onCreated={(volume) => navigate(projectPath(projectId, `volumes/${volume.id}`))}
        />
      )}
    </>
  );
}
