import { useMutation, useQuery } from "@tanstack/react-query";
import { Archive, Camera, Check, HardDrive, History, Link2, Link2Off, Maximize2, Trash2, X } from "lucide-react";
import { useState } from "react";
import { Link, useParams } from "react-router";
import { api } from "../api";
import type { Volume } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useNavigateHere, useTellElsewhere } from "../app/leaving";
import { BUSY_REFRESH_MS, isVolumeBusy, keys, LIST_REFRESH_MS, nameOr, untilLost, useBackups, useBackupsOn, useDiskGrowthOn, useSnapshots, useSnapshotsOn, useVMs, useVolumes } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { revertBlockReason, RevertDialog, snapshotBlockReason, SnapshotStatus, storedText, TakeSnapshotDialog, useSnapshotRefresh } from "./snapshotParts";
import { backupBlockReason, BackupStatus, backupStoredText, CreateBackupDialog, useBackupRefresh, volumeBackupWaiting } from "./backupParts";
import { FailureAlert } from "./failureParts";
import { AttachToVMDialog, DetachDialog, useVolumeRefresh, volumeMessage, VolumeStatus, volumeStatusText } from "./volumeParts";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Spinner, TableWrap, useConfirm } from "../ui";
import { GrowDiskDialog } from "./growParts";
import { StaleAlert } from "./listParts";
import { backupHold, growthHold, snapshotHold, WhyNot } from "./holdParts";

export function VolumeDetail() {
  const { t, language, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const volumeId = useParams().volumeId ?? "";
  const navigate = useNavigateHere();
  const { orTell } = useTellElsewhere();
  const confirm = useConfirm();
  const refresh = useVolumeRefresh(projectId);
  const vms = useVMs(projectId);
  const volumes = useVolumes(projectId);
  const [dialog, setDialog] = useState<"" | "attach" | "detach" | "snapshot" | "revert" | "backup" | "grow">("");
  const growthOn = useDiskGrowthOn();
  const snapshotRefresh = useSnapshotRefresh(projectId);
  const snapshotsOn = useSnapshotsOn();
  const snapshots = useSnapshots(projectId, snapshotsOn);
  const backupsOn = useBackupsOn();
  const backups = useBackups(projectId, backupsOn);
  const backupRefresh = useBackupRefresh(projectId);
  const cancelRestore = useMutation({
    mutationFn: () => api.cancelRestore(projectId, volumeId),
    onSettled: backupRefresh,
  });
  const acceptRestore = useMutation({
    mutationFn: () => api.acceptRestore(projectId, volumeId),
    onSettled: backupRefresh,
  });
  const detail = useQuery({
    queryKey: [...keys.volumes(projectId), volumeId],
    queryFn: ({ signal }) => api.volume(projectId, volumeId, signal),
    refetchInterval: untilLost<Volume>((query) =>
      isVolumeBusy(query.state.data?.status ?? "") || query.state.data?.growing || query.state.data?.vmMoving ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
    ),
  });
  const cancelRevert = useMutation({
    mutationFn: () => orTell({ noun: t.nounVolume, verb: t.revertCancel, name: detail.data?.name ?? volumeId }, api.cancelRevert(projectId, volumeId)),
    onSettled: snapshotRefresh,
  });
  const remove = useMutation({
    mutationFn: () => orTell({ noun: t.nounVolume, verb: t.delete, name: detail.data?.name ?? volumeId }, api.deleteVolume(projectId, volumeId)),
    onSuccess: () => {
      refresh();
      navigate(projectPath(projectId, "volumes"));
    },
  });

  const crumbs = [
    { label: projectName, to: projectPath(projectId) },
    { label: t.navVolumes, to: projectPath(projectId, "volumes") },
  ];
  if (detail.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const shown = detail.data;
  if (!shown) {
    return (
      <>
        <PageHeader crumbs={crumbs} title={volumeId} />
        <Alert tone="error">{detail.error ? errorText(detail.error) : t.detailNotFound}</Alert>
      </>
    );
  }
  const volume = shown;
  const vm = vms.data?.find((item) => item.id === volume.vmId);
  const vmName = vm?.name ?? volume.vmId ?? "";
  const own = (snapshots.data ?? []).filter((s) => s.volumeId === volume.id);
  const unknown = (query: { isLoading: boolean }) => (query.isLoading ? t.loading : t.loadFailed);
  const loadError = [vms, ...(snapshotsOn ? [snapshots] : [])].find((query) => query.isError && !query.data)?.error;
  const waiting = volumeBackupWaiting(backups.data?.data, volume);
  const busy = backupHold(t, waiting, vm?.restoreState);
  const moving = volume.vmMoving ? t.holdMoving : undefined;
  const blocked = moving ?? (volume.vmId && !vms.data ? unknown(vms) : (snapshotBlockReason(t, volume, vm) ?? busy));
  const reverting = volume.status === "Reverting";
  const ownBackups = (backups.data?.data ?? []).filter((b) => b.sourceId === volume.id);
  const restoringNow = volume.status === "Restoring" && volume.restoreState !== "Cancelling";
  // A held volume may be attached in the cluster: its status then says so, and restoreState that it is held.
  const held = volume.restoreState === "Held";
  const heldInUse = held && volume.status !== "Held";
  // What a snapshot or a backup of the volume, or its VM, keeps from happening to it.
  const ownHold = snapshotHold(t, own) ?? busy;
  const detachBlocked = vm?.status === "Deleting" ? t.errorVM_DELETING : (moving ?? busy);
  const notAvailable = volume.status === "Available" ? undefined : fill(t.revertBlockedBusy, { status: volumeStatusText(t, volume.status) });
  const attachBlocked = notAvailable ?? ownHold;
  const backupBlocked = !backups.data ? unknown(backups) : !backups.data.store.known ? t.backupStoreUnknown : (backupBlockReason(t, volume) ?? ownHold ?? growthHold(t, growthOn, volume.growing, volume.growMessage));
  const revertReason = volume.vmId || volume.status !== "Available" ? revertBlockReason(t, volume, own) : (ownHold ?? revertBlockReason(t, volume, own));
  const revertBlocked = reverting ? undefined : snapshots.data ? revertReason : unknown(snapshots);
  const growBlocked = !growthOn
    ? t.growOff
    : volume.growing
      ? t.growBusy
      : volume.restoreState
        ? t.growRestoring
        : waiting
          ? fill(t.growBackupWaiting, { name: waiting.name })
          : volume.status !== "Available" && volume.status !== "InUse"
            ? t.growNeedsState
            : moving;

  async function onCancelRestore() {
    const ok = await confirm({
      title: t.volRestoreCancel,
      message: `${volume.name} — ${t.volRestoreCancelMessage}`,
      confirmLabel: t.volRestoreCancel,
      cancelLabel: t.cancel,
      danger: true,
    });
    if (ok) {
      cancelRestore.mutate();
    }
  }

  async function onKeep() {
    const ok = await confirm({
      title: t.volRestoreKeep,
      message: `${volume.name} — ${t.volKeepMessage}`,
      confirmLabel: t.volRestoreKeep,
      cancelLabel: t.cancel,
    });
    if (ok) {
      acceptRestore.mutate();
    }
  }

  async function onDelete() {
    const ok = await confirm({
      title: fill(t.bulkDeleteTitle, { noun: t.nounVolume, verb: t.delete }),
      message: `${volume.name} — ${t.volDeleteMessage}${snapshotsOn && !snapshots.data ? ` ${t.volSnapshotsUnknown}` : own.length > 0 ? ` ${fill(t.volDeleteSnapshotsLeft, { n: own.length })}` : ""}`,
      confirmLabel: t.delete,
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
        crumbs={[...crumbs, { label: volume.name }]}
        title={
          <span className="row">
            <HardDrive size={22} aria-hidden /> {volume.name}
          </span>
        }
        badge={<VolumeStatus volume={volume} vms={vms.data} />}
        subtitle={<span className="mono">{volume.id}</span>}
        actions={
          <>
            {restoringNow && (
              <Button variant="danger" icon={X} loading={cancelRestore.isPending} onClick={onCancelRestore}>
                {t.volRestoreCancel}
              </Button>
            )}
            {held && (
              <Button icon={Check} loading={acceptRestore.isPending} onClick={onKeep}>
                {t.volRestoreKeep}
              </Button>
            )}
            {backupsOn && (
              <Button icon={Archive} disabled={Boolean(backupBlocked)} title={backupBlocked} onClick={() => setDialog("backup")}>
                {t.backupCreate}
              </Button>
            )}
            {snapshotsOn && reverting && (
              <Button icon={X} loading={cancelRevert.isPending} onClick={() => cancelRevert.mutate()}>
                {t.revertCancel}
              </Button>
            )}
            {snapshotsOn && (
              <Button icon={Camera} disabled={Boolean(blocked)} title={blocked} onClick={() => setDialog("snapshot")}>
                {t.snapTake}
              </Button>
            )}
            {snapshotsOn && !reverting && (
              <Button icon={History} disabled={Boolean(revertBlocked)} title={revertBlocked} onClick={() => setDialog("revert")}>
                {t.revertAction}
              </Button>
            )}
            <Button icon={Maximize2} disabled={Boolean(growBlocked)} title={growBlocked} onClick={() => setDialog("grow")}>
              {t.growAction}
            </Button>
            {volume.vmId ? (
              <Button icon={Link2Off} disabled={Boolean(detachBlocked)} title={detachBlocked} onClick={() => setDialog("detach")}>
                {t.volDetach}
              </Button>
            ) : (
              <Button icon={Link2} disabled={Boolean(attachBlocked)} title={attachBlocked} onClick={() => setDialog("attach")}>
                {t.volAttach}
              </Button>
            )}
            <Button
              variant="danger"
              icon={Trash2}
              disabled={Boolean(volume.vmId) || heldInUse || isVolumeBusy(volume.status) || snapshots.isLoading || Boolean(ownHold)}
              title={volume.vmId ? t.volDeleteAttachedHint : heldInUse ? t.volDiskInUse : isVolumeBusy(volume.status) ? notAvailable : ownHold}
              loading={remove.isPending}
              onClick={onDelete}
            >
              {t.delete}
            </Button>
          </>
        }
      />
      <StaleAlert query={detail} />
      {volume.vmId && <p className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>{t.volDeleteAttachedHint}</p>}
      <WhyNot
        actions={[
          { label: t.snapTake, reason: snapshotsOn ? blocked : undefined },
          { label: t.revertAction, reason: snapshotsOn ? revertBlocked : undefined },
          { label: t.growAction, reason: growBlocked },
          ...(volume.vmId ? [{ label: t.volDetach, reason: detachBlocked }] : [{ label: t.volAttach, reason: notAvailable ? undefined : attachBlocked }]),
          { label: t.delete, reason: volume.vmId || notAvailable ? undefined : ownHold },
        ]}
      />
      {loadError && <Alert tone="error">{errorText(loadError)}</Alert>}
      {volume.growing && volume.growMessage && (
        <Alert tone="warning" title={t.growFailedTitle}>
          {volume.growMessage}
        </Alert>
      )}
      {volume.stateUnread && <Alert tone="warning" title={t.loadStale} />}
      {remove.isError && <Alert tone="error">{errorText(remove.error)}</Alert>}
      {cancelRevert.isError && <Alert tone="error">{errorText(cancelRevert.error)}</Alert>}
      {cancelRestore.isError && <Alert tone="error">{errorText(cancelRestore.error)}</Alert>}
      {acceptRestore.isError && <Alert tone="error">{errorText(acceptRestore.error)}</Alert>}
      {held && (
        <FailureAlert tone="warning" title={t.volHeldTitle} reason={volume.restoreReason} message={volume.restoreError || volume.statusMessage} />
      )}
      {volume.revertError && !reverting && (
        <FailureAlert tone="warning" title={t.revertFailedTitle} reason={volume.revertReason} message={volume.revertError} />
      )}
      {volume.restoreState === "Failed" && (
        <FailureAlert tone="error" title={t.vmRestoreFailedTitle} reason={volume.restoreReason} message={volume.restoreError || volume.statusMessage} />
      )}
      {volumeMessage(t, volume, vms.data) && volume.restoreState !== "Failed" &&
        (volume.status === "Failed" || volume.status === "Attaching" || volume.status === "Detaching" || volume.status === "Reverting") && (
        <Alert tone={volume.status === "Failed" ? "error" : "info"}>{volumeMessage(t, volume, vms.data)}</Alert>
      )}
      <div className="grid-2">
        <Card title={t.volInfo}>
          <DescriptionList
            items={[
              {
                label: t.volSize,
                value: volume.growing ? (
                  <span className="row">
                    {formatBytes(volume.sizeBytes)}
                    <Badge tone="info" dot>
                      {t.growing}
                    </Badge>
                  </span>
                ) : (
                  formatBytes(volume.sizeBytes)
                ),
              },
              { label: t.status, value: volumeStatusText(t, volume.status) },
              ...(volume.sourceBackupId
                ? [{ label: t.volFromBackup, value: <Link to={projectPath(projectId, `backups/${volume.sourceBackupId}`)}>{volume.sourceBackupId}</Link> }]
                : []),
              { label: t.created, value: formatDateTime(volume.createdAt, language) },
              { label: "ID", value: <span className="mono">{volume.id}</span> },
            ]}
          />
        </Card>
        <Card title={t.volAttachedVm}>
          {volume.vmId ? (
            <div className="stack">
              <DescriptionList
                items={[
                  { label: t.kindVM, value: <Link to={projectPath(projectId, `vms/${volume.vmId}/volumes`)}>{nameOr(vm?.name, volume.vmId, vms, t.loading)}</Link> },
                  { label: t.volVmStatus, value: vm ? statusText(vm.status) : "—" },
                ]}
              />
              <div className="cell-main">
                <span className="small muted">{t.volDevicePath}</span>
                <code className="mono code-path">{volume.devicePath}</code>
                <span className="cell-sub">
                  <Link to={projectPath(projectId, `vms/${volume.vmId}/volumes`)}>{t.volGuideLink}</Link>
                </span>
              </div>
            </div>
          ) : (
            <p className="muted" style={{ margin: 0 }}>
              {t.volNotAttached}
            </p>
          )}
        </Card>
      </div>

      {snapshotsOn && (
        <Card title={snapshots.data ? `${t.navSnapshots} (${own.length})` : t.navSnapshots} actions={<Link to={projectPath(projectId, "snapshots")}>{t.snapAll}</Link>} flush>
          {own.length === 0 ? (
            <p className="muted" style={{ margin: 0, padding: 16 }}>
              {snapshots.data ? t.snapNone : unknown(snapshots)}
            </p>
          ) : (
            <TableWrap>
              <table className="table">
                <thead>
                  <tr>
                    <th>{t.name}</th>
                    <th>{t.status}</th>
                    <th className="num">{t.snapStored}</th>
                    <th>{t.created}</th>
                  </tr>
                </thead>
                <tbody>
                  {own.map((s) => (
                    <tr key={s.id}>
                      <td>
                        <Link to={projectPath(projectId, `snapshots/${s.id}`)}>{s.name}</Link>
                      </td>
                      <td>
                        <SnapshotStatus snapshot={s} />
                      </td>
                      <td className="num">{storedText(s)}</td>
                      <td className="muted">{formatDateTime(s.createdAt, language)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </TableWrap>
          )}
        </Card>
      )}

      {backupsOn && (
        <Card title={backups.data ? `${t.navBackups} (${ownBackups.length})` : t.navBackups} actions={<Link to={projectPath(projectId, "backups")}>{t.backupAll}</Link>} flush>
          {ownBackups.length === 0 ? (
            <p className="muted" style={{ margin: 0, padding: 16 }}>
              {backups.data ? t.backupNone : unknown(backups)}
            </p>
          ) : (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th>{t.name}</th>
                    <th>{t.status}</th>
                    <th className="num">{t.snapStored}</th>
                    <th>{t.created}</th>
                  </tr>
                </thead>
                <tbody>
                  {ownBackups.map((b) => (
                    <tr key={b.id}>
                      <td>
                        <Link to={projectPath(projectId, `backups/${b.id}`)}>{b.name}</Link>
                      </td>
                      <td>
                        <BackupStatus backup={b} />
                      </td>
                      <td className="num">{backupStoredText(b)}</td>
                      <td className="muted">{formatDateTime(b.createdAt, language)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      )}

      {dialog === "backup" && (
        <CreateBackupDialog projectId={projectId} volumes={[volume]} volume={volume} backups={backups.data?.data ?? []} onClose={() => setDialog("")} />
      )}
      {dialog === "revert" && <RevertDialog projectId={projectId} volume={volume} snapshots={own} onClose={() => setDialog("")} />}
      {dialog === "snapshot" && <TakeSnapshotDialog projectId={projectId} volume={volume} onClose={() => setDialog("")} />}
      {dialog === "attach" && (
        <AttachToVMDialog projectId={projectId} volume={volume} vms={vms} volumes={volumes.data ?? []} onClose={() => setDialog("")} />
      )}
      {dialog === "grow" && (
        <GrowDiskDialog
          name={volume.name}
          sizeBytes={volume.sizeBytes}
          guest={t.growVolumeGuest}
          grow={(sizeGiB) => api.growVolume(projectId, volume.id, sizeGiB)}
          onDone={() => {
            refresh();
            void detail.refetch();
          }}
          onClose={() => setDialog("")}
        />
      )}
      {dialog === "detach" && <DetachDialog projectId={projectId} volume={volume} vmName={vmName} onClose={() => setDialog("")} />}
    </>
  );
}
