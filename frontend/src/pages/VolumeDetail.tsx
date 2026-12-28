import { useMutation, useQuery } from "@tanstack/react-query";
import { Camera, HardDrive, History, Link2, Link2Off, Maximize2, Trash2, X } from "lucide-react";
import { useState } from "react";
import { Link, useParams } from "react-router";
import { api } from "../api";
import type { Volume } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useNavigateHere, useTellElsewhere } from "../app/leaving";
import { BUSY_REFRESH_MS, isVolumeBusy, keys, LIST_REFRESH_MS, nameOr, untilLost, useDiskGrowthOn, useSnapshots, useSnapshotsOn, useVMs, useVolumes } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { revertBlockReason, RevertDialog, snapshotBlockReason, SnapshotStatus, storedText, TakeSnapshotDialog, useSnapshotRefresh } from "./snapshotParts";
import { AttachToVMDialog, DetachDialog, useVolumeRefresh, volumeMessage, VolumeStatus, volumeStatusText } from "./volumeParts";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Spinner, TableWrap, useConfirm } from "../ui";
import { GrowDiskDialog } from "./growParts";
import { StaleAlert } from "./listParts";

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
  const [dialog, setDialog] = useState<"" | "attach" | "detach" | "snapshot" | "revert" | "grow">("");
  const growthOn = useDiskGrowthOn();
  const snapshotRefresh = useSnapshotRefresh(projectId);
  const snapshotsOn = useSnapshotsOn();
  const snapshots = useSnapshots(projectId, snapshotsOn);
  const detail = useQuery({
    queryKey: [...keys.volumes(projectId), volumeId],
    queryFn: ({ signal }) => api.volume(projectId, volumeId, signal),
    refetchInterval: untilLost<Volume>((query) =>
      isVolumeBusy(query.state.data?.status ?? "") || query.state.data?.growing ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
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
  const blocked = volume.vmId && !vms.data ? unknown(vms) : snapshotBlockReason(t, volume, vm);
  const reverting = volume.status === "Reverting";
  const revertBlocked = reverting ? undefined : snapshots.data ? revertBlockReason(t, volume, own) : unknown(snapshots);
  const growBlocked = !growthOn
    ? t.growOff
    : volume.growing
      ? t.growBusy
      : volume.status !== "Available" && volume.status !== "InUse"
        ? t.growNeedsState
        : undefined;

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
              <Button icon={Link2Off} onClick={() => setDialog("detach")}>
                {t.volDetach}
              </Button>
            ) : (
              <Button icon={Link2} disabled={volume.status !== "Available"} onClick={() => setDialog("attach")}>
                {t.volAttach}
              </Button>
            )}
            <Button
              variant="danger"
              icon={Trash2}
              disabled={Boolean(volume.vmId) || isVolumeBusy(volume.status) || snapshots.isLoading}
              title={volume.vmId ? t.volDeleteAttachedHint : undefined}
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
      {snapshotsOn && blocked && (
        <p className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>
          {t.snapTake}: {blocked}
        </p>
      )}
      {snapshotsOn && revertBlocked && (
        <p className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>
          {t.revertAction}: {revertBlocked}
        </p>
      )}
      {growBlocked && (
        <p className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>
          {t.growAction}: {growBlocked}
        </p>
      )}
      {loadError && <Alert tone="error">{errorText(loadError)}</Alert>}
      {volume.growing && volume.growMessage && (
        <Alert tone="warning" title={t.growFailedTitle}>
          {volume.growMessage}
        </Alert>
      )}
      {volume.stateUnread && <Alert tone="warning" title={t.loadStale} />}
      {remove.isError && <Alert tone="error">{errorText(remove.error)}</Alert>}
      {cancelRevert.isError && <Alert tone="error">{errorText(cancelRevert.error)}</Alert>}
      {volume.revertError && !reverting && (
        <Alert tone="warning" title={t.revertFailedTitle}>
          {volume.revertError}
        </Alert>
      )}
      {volume.statusMessage &&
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
