import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "../api";
import { useSnapshots, useSnapshotsOn, useVolumes } from "../app/queries";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { Alert } from "../ui";
import { BulkDeleteDialog, type DeleteFailure } from "./listParts";

// GoingVolumes shows, in a VM delete dialog, the volumes attached to the VMs and lets the person take them with the
// VMs. What goes is what is shown checked: onChange is told it, by VM, whenever it changes, and nothing when the box is
// not shown or not checked. A list read once stays shown when reading it again fails. A volume attached after the box
// was checked unchecks it, so the person looks again; one detached meanwhile is no longer shown and does not go.
// While the delete runs the box is locked: what goes was fixed when delete was pressed.
export function GoingVolumes({
  projectId,
  vms,
  locked = false,
  onChange,
}: {
  projectId: string;
  vms: Array<{ id: string; name: string }>;
  locked?: boolean;
  onChange: (going: Map<string, string[]> | undefined) => void;
}) {
  const { t } = useI18n();
  const volumes = useVolumes(projectId);
  const [checked, setChecked] = useState<string[] | null>(null);
  const names = new Map(vms.map((vm) => [vm.id, vm.name]));
  const read = (volumes.data ?? []).filter((v) => v.vmId && names.has(v.vmId));
  const added = checked !== null && read.some((v) => !checked.includes(v.id));
  // While the delete runs, what was shown when it was pressed stays shown: that is what goes.
  const [pressed, setPressed] = useState<{ attached: typeof read; taken: boolean } | null>(null);
  if (locked && pressed === null) {
    setPressed({ attached: read, taken: checked !== null && !added && read.length > 0 });
  } else if (!locked && pressed !== null) {
    setPressed(null);
  }
  const attached = pressed?.attached ?? read;
  const taken = pressed?.taken ?? (checked !== null && !added && attached.length > 0);
  const going = taken ? attached : [];
  const key = going.map((v) => `${v.vmId}/${v.id}`).join(",");
  useEffect(() => {
    if (added && !locked) {
      setChecked(null);
    }
  }, [added, locked]);
  useEffect(() => {
    if (key === "") {
      onChange(undefined);
      return;
    }
    const byVM = new Map<string, string[]>();
    for (const pair of key.split(",")) {
      const [vmId, id] = pair.split("/");
      byVM.set(vmId, [...(byVM.get(vmId) ?? []), id]);
    }
    onChange(byVM);
  }, [key, onChange]);
  if (volumes.data === undefined && pressed === null) {
    return volumes.isError ? <Alert tone="warning">{t.vmDeleteVolumesUnknown}</Alert> : null;
  }
  const n = attached.length;
  if (n === 0) {
    return null;
  }
  return (
    <>
      <ul className="pick-list">
        {attached.map((v) => (
          <li key={v.id}>
            <span>
              {v.name} · {names.get(v.vmId!)}
            </span>
            <span className="muted">{formatBytes(v.sizeBytes)}</span>
          </li>
        ))}
      </ul>
      <label className="row">
        <input type="checkbox" checked={taken} disabled={locked} onChange={(event) => setChecked(event.target.checked ? attached.map((v) => v.id) : null)} />
        {fill(t.vmDeleteVolumesCheck, { n })}
      </label>
      {taken ? <Alert tone="warning">{t.vmDeleteVolumesWarn}</Alert> : <span className="muted">{fill(t.vmDeleteVolumesKept, { n })}</span>}
    </>
  );
}

// KeptSnapshots says how many root disk snapshots of the VMs stay when the VMs are deleted: their records are kept, only
// no longer tied to a VM. Nothing is said when there are none; when they could not be read, that any stay, as the
// volume delete says it.
export function KeptSnapshots({ projectId, vms }: { projectId: string; vms: Array<{ id: string }> }) {
  const { t } = useI18n();
  const snapshots = useSnapshots(projectId, useSnapshotsOn());
  if (snapshots.isError && !snapshots.data) {
    return <p className="muted" style={{ margin: 0 }}>{t.vmDeleteSnapshotsUnknown}</p>;
  }
  const ids = new Set(vms.map((vm) => vm.id));
  const n = (snapshots.data ?? []).filter((s) => s.source === "rootdisk" && s.vmId !== undefined && ids.has(s.vmId)).length;
  return n > 0 ? <p className="muted" style={{ margin: 0 }}>{fill(t.vmDeleteSnapshotsKept, { n })}</p> : null;
}

// VMDeleteDialog deletes VMs, and the volumes attached to them when asked.
export function VMDeleteDialog({
  projectId,
  vms,
  detail,
  onClose,
  onDone,
}: {
  projectId: string;
  vms: Array<{ id: string; name: string; createdAt: string }>;
  detail?: (vmId: string) => string;
  onClose: () => void;
  onDone: (failures: DeleteFailure[]) => void;
}) {
  const { t } = useI18n();
  // What is shown checked, and what was when delete was pressed: every remove takes that, also when tried again.
  const going = useRef<Map<string, string[]>>(undefined);
  const pressed = useRef<Map<string, string[]>>(undefined);
  const setGoing = useCallback((next: Map<string, string[]> | undefined) => {
    going.current = next;
  }, []);
  return (
    <BulkDeleteDialog
      noun={t.nounVm}
      message={fill(t.vmDeleteConfirm, { names: vms.map((vm) => vm.name).join(", ") })}
      picks={vms.map((vm) => ({ id: vm.id, name: vm.name, detail: detail?.(vm.id), createdAt: vm.createdAt }))}
      extra={(running) => (
        <>
          <GoingVolumes projectId={projectId} vms={vms} locked={running} onChange={setGoing} />
          <KeptSnapshots projectId={projectId} vms={vms} />
        </>
      )}
      onStart={() => (pressed.current = going.current)}
      remove={(pick) => api.deleteVM(projectId, pick.id, pick.createdAt!, pressed.current?.get(pick.id))}
      onClose={onClose}
      onDone={onDone}
    />
  );
}
