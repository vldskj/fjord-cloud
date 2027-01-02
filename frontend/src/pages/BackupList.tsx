import { Archive, Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useBackups, useBackupsOn, useVMs, useVolumes } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { BulkDeleteDialog, useDeleteFailureText, StaleAlert } from "./listParts";
import { BackupSource, BackupStatus, backupStatusText, BackupStoreAlerts, backupStoredText, CreateBackupDialog, shownStatus, useBackupRefresh } from "./backupParts";
import { Alert, Breadcrumbs, Button, Empty, Input, ListCard, Segmented, Select, Spinner, useSelection } from "../ui";

const statuses = ["Ready", "Queued", "Running", "Failed", "Missing"];

export function BackupList() {
  const { t, language, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const on = useBackupsOn();
  const refresh = useBackupRefresh(projectId);
  const failureText = useDeleteFailureText();
  const backups = useBackups(projectId, on);
  const volumes = useVolumes(projectId);
  const vms = useVMs(projectId);
  const [kind, setKind] = useState<"all" | "volume" | "vm">("all");
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("all");
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");

  const all = backups.data?.data ?? [];
  const store = backups.data?.store;
  const query = search.trim().toLowerCase();
  const visible = all.filter((b) => (kind === "all" || b.kind === kind) && (status === "all" || shownStatus(b) === status) && (!query || `${b.name} ${b.sourceName}`.toLowerCase().includes(query)));
  const selection = useSelection(visible, (b) => b.id);
  // A backup a volume or VM is still being made from cannot be deleted; the API refuses it too.
  const restoring = new Set(
    [...(volumes.data ?? []), ...(vms.data ?? [])].filter((v) => v.sourceBackupId && v.restoreState && v.restoreState !== "Failed").map((v) => v.sourceBackupId),
  );
  const skipText = (id: string, ready: boolean) => (restoring.has(id) ? t.backupSkipRestoring : ready && store && !store.known ? t.errorBACKUP_STORE_UNKNOWN : undefined);

  return (
    <>
      <Breadcrumbs crumbs={[{ label: projectName, to: projectPath(projectId) }, { label: t.navBackups }]} />
      {deleteError && <Alert tone="error">{deleteError}</Alert>}
      <BackupStoreAlerts store={store} language={language} list />
      <StaleAlert query={backups} />
      <ListCard
        title={t.backupTitle}
        count={backups.data ? all.length : undefined}
        actions={
          <>
            <Button
              icon={Trash2}
              disabled={selection.picked.length === 0}
              onClick={() => {
                setDeleteError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button variant="primary" icon={Plus} disabled={!on || !store?.known} title={store && !store.known ? t.backupStoreUnknown : undefined} onClick={() => setCreating(true)}>
              {t.backupCreate}
            </Button>
          </>
        }
        filters={
          <>
            <Segmented
              label={t.backupSourceKind}
              name="backup-kind"
              value={kind}
              onChange={setKind}
              options={[
                { value: "all", label: t.backupKindAll },
                { value: "volume", label: t.backupKindVolume },
                { value: "vm", label: t.backupKindVM },
              ]}
            />
            <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
              <Search size={16} className="muted" aria-hidden />
              <Input type="search" aria-label={t.backupSearch} placeholder={t.backupSearch} value={search} onChange={(event) => setSearch(event.target.value)} />
            </div>
            <Select aria-label={t.status} value={status} onChange={(event) => setStatus(event.target.value)} style={{ width: "auto" }}>
              <option value="all">{t.volAllStatuses}</option>
              {statuses.map((s) => (
                <option key={s} value={s}>
                  {backupStatusText(t, s)}
                </option>
              ))}
            </Select>
          </>
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
      >
        {on === false ? (
          <div style={{ padding: 16 }}>
            <Alert tone="info">{t.errorBACKUPS_UNAVAILABLE}</Alert>
          </div>
        ) : on === undefined || backups.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : backups.isError && !backups.data ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(backups.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty icon={Archive} title={t.backupEmpty} />
        ) : visible.length === 0 ? (
          <Empty title={t.noMatch} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input type="checkbox" aria-label={t.vmSelectAll} checked={selection.allPicked} onChange={selection.toggleAll} />
                  </th>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th>{t.backupSource}</th>
                  <th className="num">{t.volSize}</th>
                  <th className="num">{t.snapStored}</th>
                  <th>{t.created}</th>
                </tr>
              </thead>
              <tbody>
                {visible.map((b) => (
                  <tr key={b.id} className={selection.isPicked(b) ? "is-selected" : undefined}>
                    <td className="col-check">
                      <input type="checkbox" aria-label={fill(t.vmSelect, { name: b.name })} checked={selection.isPicked(b)} onChange={() => selection.toggle(b)} />
                    </td>
                    <td>
                      <Link to={projectPath(projectId, `backups/${b.id}`)}>{b.name}</Link>
                    </td>
                    <td>
                      <BackupStatus backup={b} />
                    </td>
                    <td>
                      <BackupSource projectId={projectId} backup={b} volumes={volumes.data} vms={vms.data} />
                    </td>
                    <td className="num">{formatBytes(b.sizeBytes)}</td>
                    <td className="num">{backupStoredText(b)}</td>
                    <td className="muted">{formatDateTime(b.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </ListCard>

      {creating && <CreateBackupDialog projectId={projectId} volumes={volumes.data ?? []} vms={vms.data} backups={all} onClose={() => setCreating(false)} />}
      {deleting && (
        <BulkDeleteDialog
          noun={t.nounBackup}
          message={t.backupDeleteMessage}
          picks={selection.picked.map((b) => ({
            id: b.id,
            name: b.name,
            detail: backupStoredText(b),
            skip: b.status === "Deleting" || b.status === "Cancelling" ? backupStatusText(t, b.status) : skipText(b.id, b.status === "Ready"),
          }))}
          remove={(pick) => api.deleteBackup(projectId, pick.id)}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setDeleting(false);
            setDeleteError(failureText(failures));
            selection.clear();
            refresh();
          }}
        />
      )}
    </>
  );
}
