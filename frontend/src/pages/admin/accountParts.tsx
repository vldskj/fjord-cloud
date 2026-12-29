import { Check, Copy } from "lucide-react";
import { useState } from "react";
import type { ProjectContents, ProjectSummary } from "../../api";
import { copyText } from "../../app/clipboard";
import { formatBytes, formatCpu } from "../../format";
import { useI18n } from "../../i18n";
import { Alert, Button, Modal } from "../../ui";

// usageTexts gives the numbers of a project as they are shown, and a dash for what the API did not say.
export function usageTexts({ cpuMillis, memoryBytes, diskBytes }: ProjectSummary) {
  const size = (bytes?: number) => (bytes === undefined ? "—" : bytes ? formatBytes(bytes) : "0 GiB");
  return { cpu: cpuMillis === undefined ? "—" : formatCpu(cpuMillis), memory: size(memoryBytes), disk: size(diskBytes) };
}

// useContentsText lists what is in a project, as in "가상 머신 3, VPC 1", or gives "" for an empty one.
export function useContentsText() {
  const { t } = useI18n();
  const labels: Record<keyof ProjectContents, string> = {
    vms: t.navVMs,
    containers: t.navContainers,
    kubernetesClusters: t.prjKubernetes,
    volumes: t.navVolumes,
    snapshots: t.navSnapshots,
    images: t.navImages,
    networks: t.navVPCs,
    loadBalancers: t.navLoadBalancers,
    floatingIps: t.navFloatingIps,
    backups: t.navBackups,
  };
  return (contents: ProjectContents) =>
    (Object.keys(labels) as Array<keyof ProjectContents>)
      .filter((kind) => contents[kind] > 0)
      .map((kind) => `${labels[kind]} ${contents[kind]}`)
      .join(", ");
}

// CheckList picks some of a few named things.
export function CheckList({
  label,
  options,
  picked,
  onChange,
  empty,
}: {
  label: string;
  options: Array<{ id: string; name: string }>;
  picked: string[];
  onChange: (picked: string[]) => void;
  empty: string;
}) {
  return (
    <fieldset className="field check-field">
      <legend>{label}</legend>
      {options.length === 0 ? (
        <span className="muted">{empty}</span>
      ) : (
        <div className="check-list">
          {options.map((option) => (
            <label key={option.id} className="check">
              <input
                type="checkbox"
                checked={picked.includes(option.id)}
                onChange={(event) => onChange(event.target.checked ? [...picked, option.id] : picked.filter((id) => id !== option.id))}
              />
              <span>{option.name}</span>
              <span className="muted small mono">{option.id}</span>
            </label>
          ))}
        </div>
      )}
    </fieldset>
  );
}

// TemporaryPassword shows a password the API gives only once, so only its own button closes it.
export function TemporaryPassword({ name, id, password, onClose }: { name: string; id: string; password: string; onClose: () => void }) {
  const { t } = useI18n();
  const [copied, setCopied] = useState(false);
  return (
    <Modal
      title={t.temporaryPassword}
      persistent
      onClose={onClose}
      footer={
        <Button variant="primary" onClick={onClose}>
          {t.close}
        </Button>
      }
    >
      <div className="stack">
        <p style={{ margin: 0 }}>
          <strong>{name}</strong> <span className="muted mono">{id}</span>
        </p>
        <div className="row secret">
          <code data-testid="temporary-password">{password}</code>
          <Button size="sm" icon={copied ? Check : Copy} onClick={() => void copyText(password).then(setCopied)}>
            {copied ? t.copied : t.copy}
          </Button>
        </div>
        <Alert tone="warning">{t.temporaryPasswordOnce}</Alert>
      </div>
    </Modal>
  );
}
