import { useState } from "react";
import { api } from "../api";
import { useVolumes } from "../app/queries";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { Alert } from "../ui";
import { BulkDeleteDialog, type DeleteFailure } from "./listParts";

// GoingVolumes shows, in a VM delete dialog, the volumes attached to the VMs and lets the person take them with the
// VMs. Only the volumes shown when they checked it go: one attached after that stays. onChange is told them, by VM, or
// nothing when the box is not checked.
export function GoingVolumes({
  projectId,
  vms,
  onChange,
}: {
  projectId: string;
  vms: Array<{ id: string; name: string }>;
  onChange: (going: Map<string, string[]> | undefined) => void;
}) {
  const { t } = useI18n();
  const volumes = useVolumes(projectId);
  const [taken, setTaken] = useState(false);
  const names = new Map(vms.map((vm) => [vm.id, vm.name]));
  const attached = (volumes.data ?? []).filter((v) => v.vmId && names.has(v.vmId));
  const n = attached.length;
  if (volumes.isError) {
    return <Alert tone="warning">{t.vmDeleteVolumesUnknown}</Alert>;
  }
  if (n === 0) {
    return null;
  }
  const take = (checked: boolean) => {
    setTaken(checked);
    if (!checked) {
      onChange(undefined);
      return;
    }
    const going = new Map<string, string[]>();
    for (const v of attached) {
      going.set(v.vmId!, [...(going.get(v.vmId!) ?? []), v.id]);
    }
    onChange(going);
  };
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
        <input type="checkbox" checked={taken} onChange={(event) => take(event.target.checked)} />
        {fill(t.vmDeleteVolumesCheck, { n })}
      </label>
      {taken ? <Alert tone="warning">{t.vmDeleteVolumesWarn}</Alert> : <span className="muted">{fill(t.vmDeleteVolumesKept, { n })}</span>}
    </>
  );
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
  const [going, setGoing] = useState<Map<string, string[]>>();
  return (
    <BulkDeleteDialog
      noun={t.nounVm}
      message={fill(t.vmDeleteConfirm, { names: vms.map((vm) => vm.name).join(", ") })}
      picks={vms.map((vm) => ({ id: vm.id, name: vm.name, detail: detail?.(vm.id), createdAt: vm.createdAt }))}
      extra={<GoingVolumes projectId={projectId} vms={vms} onChange={setGoing} />}
      remove={(pick) => api.deleteVM(projectId, pick.id, pick.createdAt!, going?.get(pick.id))}
      onClose={onClose}
      onDone={onDone}
    />
  );
}
