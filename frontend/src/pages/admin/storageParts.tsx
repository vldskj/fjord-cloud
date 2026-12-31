import { Link } from "react-router";
import type { Storage } from "../../api";
import { fill, formatBytes } from "../../format";
import type { Messages } from "../../i18n";
import { useI18n } from "../../i18n";
import { Alert, Badge, Empty, TableWrap } from "../../ui";
import { Share, since } from "./hostParts";

const storagePath = (name: string) => `/admin/cluster/storages/${encodeURIComponent(name)}`;

type Usage = NonNullable<Storage["usage"]>;

// percentOf is rounded down: it says 80% only from where the API warns.
export const percentOf = (usage: Usage) => Math.floor((usage.usedBytes / usage.totalBytes) * 100);

// isOld tells that the usage is the last one there was, not what is used now.
export const isOld = (storage: Storage) => storage.state === "noAnswer" || storage.state === "unknown";

export const barTone = (storage: Storage) => (isOld(storage) ? "old" : storage.state === "ok" ? undefined : (storage.state as "low" | "veryLow"));

export function kindText(storage: Storage, t: Messages): string {
  return { nfs: "NFS", other: t.storageOther, unread: t.statusUnknown }[storage.kind];
}

export function usedFor(storage: Storage, t: Messages): string {
  return [storage.vmDisks && t.storageVmDisks, storage.system && t.storageSystem].filter(Boolean).join(", ") || "—";
}

export function StorageBadge({ storage }: { storage: Storage }) {
  const { t } = useI18n();
  const [tone, text] = ({
    ok: ["success", t.hostReady],
    low: ["warning", t.storageLow],
    veryLow: ["error", t.storageVeryLow],
    noAnswer: ["error", t.hostNoAnswer],
    unknown: ["neutral", t.statusUnknown],
  } as const)[storage.state];
  return <Badge tone={tone} dot>{text}</Badge>;
}

export function StorageAlert({ storage }: { storage: Storage }) {
  const { t, language } = useI18n();
  const { name, state, usage } = storage;
  if (state === "noAnswer") {
    return (
      <Alert tone="error" title={fill(t.storageDownTitle, { name })}>
        {[storage.since && fill(t.storageDownSince, { time: since(storage.since, language) }), usage && fill(t.storageDownUsage, { time: since(usage.at, language) })]
          .filter(Boolean)
          .join(" ")}
      </Alert>
    );
  }
  return usage && (state === "low" || state === "veryLow") ? (
    <Alert
      tone={state === "low" ? "warning" : "error"}
      title={fill(t.storageLowTitle, { name, percent: percentOf(usage), left: formatBytes(Math.max(0, usage.totalBytes - usage.usedBytes)) })}
    >
      {storage.vmDisks ? t.storageLowVms : t.storageLowSystem}
    </Alert>
  ) : null;
}

// StorageStat has no sum of the storages: one can be full while the others have much left.
export function StorageStat({ storages }: { storages: Storage[] }) {
  const { t } = useI18n();
  const fullest = storages
    .flatMap((storage) => (storage.usage && storage.state !== "unknown" ? [{ name: storage.name, percent: percentOf(storage.usage) }] : []))
    .sort((a, b) => b.percent - a.percent)[0];
  return (
    <div className="stat">
      <span className="stat-label">{t.storage}</span>
      <span className="stat-value">
        {storages.filter((storage) => storage.state === "ok").length} <small>{fill(t.hostsReady, { n: storages.length })}</small>
      </span>
      <span className="stat-note">{fullest ? fill(t.storageFullest, fullest) : t.storageUsageUnknown}</span>
    </div>
  );
}

export function StorageTable({ storages }: { storages: Storage[] }) {
  const { t, language } = useI18n();
  if (storages.length === 0) {
    return <Empty title={t.storageNone} />;
  }
  return (
    <TableWrap>
      <table className="table">
        <thead>
          <tr>
            <th>{t.name}</th>
            <th>{t.kind}</th>
            <th>{t.status}</th>
            <th>{t.storageUse}</th>
            <th style={{ width: "32%" }}>{t.hostUsed}</th>
            <th className="num">{t.hostGiven}</th>
          </tr>
        </thead>
        <tbody>
          {storages.map((storage) => {
            const { usage, allocatedBytes } = storage;
            return (
              <tr key={storage.name || storage.claim}>
                <td>
                  {storage.claim ? (
                    <div className="cell-main">
                      <span className="muted">{t.statusUnknown}</span>
                      <span className="cell-sub">{fill(t.storageOfVolume, { name: storage.claim })}</span>
                    </div>
                  ) : (
                    <Link to={storagePath(storage.name)}>{storage.name}</Link>
                  )}
                </td>
                <td>{kindText(storage, t)}</td>
                <td>
                  <div className="cell-main">
                    <span className="row"><StorageBadge storage={storage} /></span>
                    {storage.since && <span className="cell-sub">{fill(t.hostSince, { time: since(storage.since, language) })}</span>}
                  </div>
                </td>
                <td>{usedFor(storage, t)}</td>
                <td>
                  <Share used={usage?.usedBytes} given={usage ? allocatedBytes ?? undefined : undefined} all={usage?.totalBytes} tone={barTone(storage)}>
                    <div className="share-text">
                      {usage ? (
                        <>
                          <span>{`${formatBytes(usage.usedBytes)} / ${formatBytes(usage.totalBytes)}`}</span>
                          <span className="muted">{isOld(storage) ? fill(t.hostAsOf, { time: since(usage.at, language) }) : `${percentOf(usage)}%`}</span>
                        </>
                      ) : (
                        <span className="muted">{t.statusUnknown}</span>
                      )}
                    </div>
                  </Share>
                </td>
                <td className="num">{allocatedBytes === null ? "—" : formatBytes(allocatedBytes)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </TableWrap>
  );
}
