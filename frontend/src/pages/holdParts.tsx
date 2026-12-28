import type { Backup, Snapshot } from "../api";
import { fill } from "../format";
import type { Messages } from "../i18n";

// What the API refuses while something else goes on with the same VM or volume. The pages say so before it is asked.

// snapshotHold says why a disk that these snapshots are of may not start to be used, change or go: one is still being
// taken from it, or failed and may still be copying it.
export function snapshotHold(t: Messages, snapshots: Snapshot[]): string | undefined {
  if (snapshots.some((s) => s.status === "Creating")) {
    return t.holdSnapshot;
  }
  return snapshots.some((s) => s.status === "Failed") ? t.holdSnapshotFailed : undefined;
}

// backupHold says why what is to be backed up may not change: its backup, waiting or running, or what it is made from.
export function backupHold(t: Messages, backup?: Backup, restoreState?: string): string | undefined {
  return restoreState ? t.errorVM_RESTORING : backup && fill(t.holdBackup, { name: backup.name });
}

// WhyNot names the actions of a page's header that cannot be done now, those with the same reason in one line.
export function WhyNot({ actions }: { actions: { label: string; reason?: string }[] }) {
  const lines = new Map<string, string[]>();
  for (const { label, reason } of actions) {
    if (reason) {
      lines.set(reason, [...(lines.get(reason) ?? []), label]);
    }
  }
  return [...lines].map(([reason, labels]) => (
    <p key={reason} className="muted small" style={{ margin: "-8px 0 0", textAlign: "right" }}>
      {labels.join(" · ")}: {reason}
    </p>
  ));
}
