import { useQuery } from "@tanstack/react-query";
import { Link, useParams } from "react-router";
import { api } from "../../api";
import type { Storage, StorageAmounts, StorageDetail as Detail, StorageUsage } from "../../api";
import { keys, untilLost } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { useI18n } from "../../i18n";
import type { Messages } from "../../i18n";
import { Alert, Card, DescriptionList, Empty, PageHeader, Spinner, TableWrap } from "../../ui";
import { StaleAlert } from "../listParts";
import { UsageCharts } from "../vmMonitoringTab";
import type { Chart } from "../vmMonitoringTab";
import { Share, since } from "./hostParts";
import { barTone, isOld, kindText, percentOf, StorageAlert, StorageBadge, usedFor } from "./storageParts";

const RANGES = ["1h", "24h", "7d"] as const;

function chartsOf(usage: StorageUsage | undefined, t: Messages): Chart[] {
  const total = usage?.totalBytes;
  return [
    {
      title: t.storageUsage, max: total || undefined, tick: formatBytes, of: total ? fill(t.usageOf, { total: formatBytes(total) }) : undefined, rest: t.storageLeft,
      marks: total ? [80, 90].map((percent) => ({ value: (total * percent) / 100, label: `${percent}%`, error: percent === 90 })) : undefined,
      lines: [{ measure: "usedBytes", name: t.storageUsage, format: formatBytes }],
    },
  ];
}

const amountsOf = (t: Messages) =>
  [
    { of: "rootDiskBytes", text: t.storageRootDisks },
    { of: "volumeBytes", text: t.navVolumes },
    { of: "imageBytes", text: t.navImages },
    { of: "snapshotBytes", text: t.navSnapshots },
  ] as const;

export function StorageDetail() {
  const { t, language, errorText } = useI18n();
  const { storageName = "" } = useParams();
  const query = useQuery({
    queryKey: keys.adminStorage(storageName),
    queryFn: ({ signal }) => api.admin.storage(storageName, signal),
    refetchInterval: untilLost<Detail>(60000),
  });
  const crumbs = [{ label: t.adminClusterTitle, to: "/admin/cluster" }, { label: storageName }];
  if (query.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const storage = query.data;
  if (!storage) {
    return (
      <>
        <PageHeader title={storageName} crumbs={crumbs} />
        <Alert tone="error">{errorText(query.error)}</Alert>
      </>
    );
  }
  const { usage } = storage;
  return (
    <>
      <PageHeader title={storage.name} crumbs={crumbs} badge={<StorageBadge storage={storage} />} />
      <StaleAlert query={query} />
      <StorageAlert storage={storage} />
      <Totals storage={storage} />
      {!usage && storage.kind === "other" ? (
        <Card title={t.storageUsage}>
          <Empty title={t.storageNoTotal} />
        </Card>
      ) : (
        <UsageCharts
          queryKey={[...keys.adminStorage(storageName), "usage"]}
          ranges={RANGES}
          load={(range, signal) => api.admin.storageUsage(storageName, range, signal)}
          charts={(data) => chartsOf(data, t)}
          off={t.hostNoAnswer}
        />
      )}
      {storage.vmDisks && <Allocated storage={storage} />}
      <Card title={t.detailEssentials}>
        <DescriptionList
          items={[
            { label: t.kind, value: kindText(storage, t) },
            { label: t.storageUse, value: usedFor(storage, t) },
            ...(storage.server
              ? [
                  { label: t.storageServer, value: <span className="mono">{storage.server}</span> },
                  { label: t.storagePath, value: <span className="mono">{storage.path || "—"}</span> },
                ]
              : [{ label: t.storageDriver, value: storage.driver ? <span className="mono">{storage.driver}</span> : t.statusUnknown }]),
            { label: t.storageDiskLimit, value: storage.kind === "nfs" ? t.storageNoDiskLimit : t.statusUnknown },
            { label: t.storageReadAt, value: usage ? formatDateTime(usage.at, language) : t.statusUnknown },
          ]}
        />
      </Card>
    </>
  );
}

function Totals({ storage }: { storage: Storage }) {
  const { t, language } = useI18n();
  const { usage, allocatedBytes: given } = storage;
  const asOf = usage && isOld(storage) && <span className="stat-note">{fill(t.hostAsOf, { time: since(usage.at, language) })}</span>;
  return (
    <div className="stat-grid">
      <div className="stat">
        <span className="stat-label">{t.storageLeft}</span>
        <span className="stat-value">
          {usage ? formatBytes(Math.max(0, usage.totalBytes - usage.usedBytes)) : "—"} {!usage && <small>{t.statusUnknown}</small>}
        </span>
        {asOf}
      </div>
      <div className="stat">
        <span className="stat-label">{t.hostUsed}</span>
        <span className="stat-value">
          {usage ? formatBytes(usage.usedBytes) : "—"} <small>{usage ? `/ ${formatBytes(usage.totalBytes)} · ${percentOf(usage)}%` : t.statusUnknown}</small>
        </span>
        {usage && <Share used={usage.usedBytes} all={usage.totalBytes} tone={barTone(storage)} />}
        {asOf}
      </div>
      {given !== null && (
        <div className="stat">
          <span className="stat-label">{t.hostGiven}</span>
          <span className="stat-value">
            {formatBytes(given)} {usage && <small>{fill(t.storageOfAll, { percent: Math.round((given / usage.totalBytes) * 100) })}</small>}
          </span>
          {usage && given > usage.totalBytes && <span className="stat-note is-over">{fill(t.storageOver, { size: formatBytes(given - usage.totalBytes) })}</span>}
        </div>
      )}
    </div>
  );
}

function Allocated({ storage }: { storage: Detail }) {
  const { t } = useI18n();
  const amounts = amountsOf(t);
  const none: StorageAmounts = { rootDiskBytes: 0, volumeBytes: 0, imageBytes: 0, snapshotBytes: 0 };
  const shared: StorageAmounts = { ...none, imageBytes: storage.publicImageBytes };
  const rows = [
    ...storage.projects.map((project) => ({ id: project.projectId, name: project.projectName, given: project as StorageAmounts })),
    ...(storage.publicImageBytes > 0 ? [{ id: "", name: t.navPublicImages, given: shared }] : []),
  ];
  const sum = (given: StorageAmounts) => amounts.reduce((total, { of }) => total + given[of], 0);
  const all = rows.reduce((total, row) => total + sum(row.given), 0);
  return (
    <>
      <Card title={t.storageByKind}>
        {all === 0 ? (
          <Empty title={t.storageNothing} />
        ) : (
          <dl className="storage-kinds">
            {amounts.map(({ of, text }) => {
              const bytes = rows.reduce((total, row) => total + row.given[of], 0);
              return (
                <div key={of}>
                  <dt>{text}</dt>
                  <dd><Share used={bytes} all={all} /></dd>
                  <dd>{formatBytes(bytes)}</dd>
                  <dd className="muted">{Math.round((bytes / all) * 100)}%</dd>
                </div>
              );
            })}
          </dl>
        )}
      </Card>
      <Card
        title={
          <>
            {t.storageByProject} <span className="list-card-count">({storage.projects.length})</span>
          </>
        }
        flush
      >
        {rows.length === 0 ? (
          <Empty title={t.storageNothing} />
        ) : (
          <TableWrap>
            <table className="table">
              <thead>
                <tr>
                  <th>{t.detailProject}</th>
                  {amounts.map(({ of, text }) => <th key={of} className="num">{text}</th>)}
                  <th className="num">{t.storageSum}</th>
                </tr>
              </thead>
              <tbody>
                {rows.map(({ id, name, given }) => (
                  <tr key={id}>
                    <td>{id ? <Link to={`/admin/projects/${encodeURIComponent(id)}`}>{name}</Link> : name}</td>
                    {amounts.map(({ of }) => <td key={of} className={given[of] ? "num" : "num muted"}>{given[of] ? formatBytes(given[of]) : 0}</td>)}
                    <td className="num"><strong>{formatBytes(sum(given))}</strong></td>
                  </tr>
                ))}
              </tbody>
            </table>
          </TableWrap>
        )}
      </Card>
    </>
  );
}
