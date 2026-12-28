import { useMutation } from "@tanstack/react-query";
import { Camera, History, X } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../api";
import type { VirtualMachine } from "../api";
import { projectPath } from "../app/Layout";
import { useSnapshots } from "../app/queries";
import { useTellElsewhere } from "../app/leaving";
import { formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { noReadySnapshot, RevertDialog, rootSnapshotBlockReason, SnapshotStatus, storedText, TakeSnapshotDialog, useSnapshotRefresh } from "./snapshotParts";
import { Alert, Button, Card, Spinner } from "../ui";
import { snapshotHold } from "./holdParts";

// SnapshotsTab lists the snapshots of a VM's root disk, and takes them and reverts to them while the VM is
// stopped. status is the VM's status as its page shows it, and hold what else keeps it from both.
export function SnapshotsTab({ projectId, vm, status, hold }: { projectId: string; vm: VirtualMachine; status: string; hold?: string }) {
  const { t, language, statusText, errorText } = useI18n();
  const snapshots = useSnapshots(projectId, true);
  const refresh = useSnapshotRefresh(projectId);
  const [dialog, setDialog] = useState<"" | "snapshot" | "revert">("");
  const own = (snapshots.data ?? []).filter((s) => s.source === "rootdisk" && s.vmId === vm.id);
  const reverting = Boolean(vm.revertingTo);
  const blocked = rootSnapshotBlockReason(t, statusText, status) ?? hold;
  const ownHold = snapshotHold(t, own);
  const revertBlocked = blocked ?? ownHold ?? noReadySnapshot(t, own);
  const { orTell } = useTellElsewhere();
  const cancel = useMutation({
    mutationFn: () => orTell({ noun: t.nounVm, verb: t.revertCancel, name: vm.name }, api.cancelVMRevert(projectId, vm.id, vm.createdAt)),
    onSettled: refresh,
  });

  return (
    <div className="stack">
      {snapshots.isError && <Alert tone="error">{errorText(snapshots.error)}</Alert>}
      {cancel.isError && <Alert tone="error">{errorText(cancel.error)}</Alert>}
      <Card
        title={snapshots.data ? `${t.vmRootSnapTitle} (${own.length})` : t.vmRootSnapTitle}
        actions={
          <span className="row">
            {reverting ? (
              <Button icon={X} loading={cancel.isPending} onClick={() => cancel.mutate()}>
                {t.revertCancel}
              </Button>
            ) : (
              <Button icon={History} disabled={Boolean(revertBlocked)} title={revertBlocked} onClick={() => setDialog("revert")}>
                {t.revertAction}
              </Button>
            )}
            <Button variant="primary" icon={Camera} disabled={Boolean(blocked)} title={blocked} onClick={() => setDialog("snapshot")}>
              {t.snapTake}
            </Button>
          </span>
        }
        flush
      >
        {(blocked ?? ownHold) && !reverting && (
          <p className="muted small" style={{ margin: 0, padding: "8px 16px 0", textAlign: "right" }}>
            {blocked ?? `${t.revertAction}: ${ownHold}`}
          </p>
        )}
        {snapshots.isLoading ? (
          <div style={{ padding: 16 }}>
            <Spinner label={t.loading} />
          </div>
        ) : own.length === 0 ? (
          <p className="muted" style={{ margin: 0, padding: 16 }}>
            {snapshots.data ? t.vmRootSnapNone : t.loadFailed}
          </p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th className="num">{t.volSize}</th>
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
                    <td className="num">{formatBytes(s.sizeBytes)}</td>
                    <td className="num">{storedText(s)}</td>
                    <td className="muted">{formatDateTime(s.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      {dialog === "snapshot" && <TakeSnapshotDialog projectId={projectId} vm={vm} onClose={() => setDialog("")} />}
      {dialog === "revert" && <RevertDialog projectId={projectId} vm={vm} snapshots={own} onClose={() => setDialog("")} />}
    </div>
  );
}
