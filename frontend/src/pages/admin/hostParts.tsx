import type { ReactNode } from "react";
import type { Host } from "../../api";
import { fill, formatDateTime, formatTime } from "../../format";
import type { Language, Messages } from "../../i18n";
import { useI18n } from "../../i18n";
import { Alert, Badge } from "../../ui";

export const hostPath = (name: string) => `/admin/cluster/hosts/${encodeURIComponent(name)}`;

const whyTexts: Record<string, keyof Messages> = {
  NoAnswer: "hostNoAnswer",
  NotReady: "hostNotReady",
  Cordoned: "hostCordoned",
  ControlPlane: "hostControlPlane",
  NotVirtualized: "hostNotVirtualized",
  NoKVM: "hostNoKvm",
  Tainted: "hostTainted",
  MemoryPressure: "hostMemoryPressure",
  DiskPressure: "hostDiskPressure",
};

export function whyNoVms(host: Host, t: Messages): string {
  const key = whyTexts[host.whyNoVms ?? ""];
  return key ? String(t[key]) : host.whyNoVms ?? "";
}

// since is the time alone for today, as on a clock that is looked at now.
export function since(iso: string, language: Language): string {
  return new Date(iso).toDateString() === new Date().toDateString() ? formatTime(iso, language) : formatDateTime(iso, language);
}

export function HostBadges({ host }: { host: Host }) {
  const { t } = useI18n();
  return (
    <span className="row">
      <Badge tone={host.status === "Ready" ? "success" : "error"} dot>
        {{ Ready: t.hostReady, NotReady: t.hostNotReady, NoAnswer: t.hostNoAnswer }[host.status]}
      </Badge>
      {host.cordoned && <Badge tone="warning">{t.hostCordoned}</Badge>}
      {host.memoryPressure && <Badge tone="warning">{t.hostMemoryPressure}</Badge>}
      {host.diskPressure && <Badge tone="warning">{t.hostDiskPressure}</Badge>}
    </span>
  );
}

export function HostDown({ host }: { host: Host }) {
  const { t, language } = useI18n();
  return host.status === "NoAnswer" ? (
    <Alert tone="error" title={fill(t.hostDownTitle, { name: host.name })}>
      {[host.heardAt && `${fill(t.hostSince, { time: since(host.heardAt, language) })}.`, host.load && fill(t.hostDownVms, { n: host.load.vms })].filter(Boolean).join(" ")}
    </Alert>
  ) : null;
}

type ShareProps = { used?: number | null; given?: number; all?: number | null; tone?: "low" | "veryLow" | "old"; children?: ReactNode };

// Share draws how much of something is used, with a mark at how much is given out. Without a use that is known the bar
// is empty, and the text beside it has to say so.
export function Share({ used, given, all, tone, children }: ShareProps) {
  const at = (amount?: number | null) => (all && amount ? Math.min(100, (amount / all) * 100) : 0);
  return (
    <div className={tone ? `share share-${tone}` : "share"}>
      <div className="share-bar" aria-hidden>
        <div style={{ width: `${at(used)}%` }} />
        {given !== undefined && Boolean(all) && <i style={{ left: `${at(given)}%` }} />}
      </div>
      {children}
    </div>
  );
}
