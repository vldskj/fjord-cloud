import { useQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { Link } from "react-router";
import { api } from "../../api";
import type { Host, Storage } from "../../api";
import { keys, LIST_REFRESH_MS, useBackupsOn } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { statusTone, useI18n } from "../../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Spinner, TableWrap } from "../../ui";
import { StaleAlert } from "../listParts";
import { HostBadges, HostDown, hostPath, Share, since, whyNoVms } from "./hostParts";
import { StorageAlert, StorageStat, StorageTable } from "./storageParts";

export function Cluster() {
  const { t, statusText, errorText } = useI18n();
  const preflight = useQuery({ queryKey: keys.preflight, queryFn: ({ signal }) => api.preflight(signal), refetchInterval: LIST_REFRESH_MS });
  const hosts = useQuery({ queryKey: keys.adminHosts, queryFn: ({ signal }) => api.admin.hosts(signal), refetchInterval: LIST_REFRESH_MS });
  const storages = useQuery({ queryKey: keys.adminStorages, queryFn: ({ signal }) => api.admin.storages(signal), refetchInterval: 60000 });
  // The checks do not look at how the storages are. What is wrong goes before what could not be read. A storage that is
  // unknown does not count: some can never tell.
  const checked = preflight.isError ? "Unknown" : preflight.data?.status;
  const status = storages.data?.some((storage) => storage.state === "veryLow" || storage.state === "noAnswer")
    ? "Error"
    : checked !== "Failed" && (hosts.isError || storages.isError)
      ? "Unknown"
      : checked;
  const backupsOn = useBackupsOn();

  return (
    <>
      <PageHeader
        title={t.adminClusterTitle}
        badge={
          status && (
            <Badge tone={statusTone(status)} dot>
              {statusText(status)}
            </Badge>
          )
        }
        actions={
          <Button icon={RefreshCw} loading={preflight.isFetching || hosts.isFetching || storages.isFetching} onClick={() => void Promise.all([preflight.refetch(), hosts.refetch(), storages.refetch()])}>
            {t.adminRecheck}
          </Button>
        }
      />

      <StaleAlert query={hosts.isError && hosts.data ? hosts : storages} />
      {hosts.data?.map((host) => <HostDown key={host.name} host={host} />)}
      {storages.data?.map((storage) => <StorageAlert key={storage.name || storage.claim} storage={storage} />)}
      {hosts.data && <Totals hosts={hosts.data} storages={storages.data} />}
      <Card
        title={
          <>
            {t.host} {hosts.data && <span className="list-card-count">({hosts.data.length})</span>}
          </>
        }
        flush
      >
        {hosts.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : hosts.data ? (
          <>
            <HostTable hosts={hosts.data} />
            <div className="share-key">
              <span><b />{t.hostUsed}</span>
              <span><i />{t.hostGiven}</span>
            </div>
          </>
        ) : (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(hosts.error)}</Alert>
          </div>
        )}
      </Card>

      <Card
        title={
          <>
            {t.storage} {storages.data && <span className="list-card-count">({storages.data.length})</span>}
          </>
        }
        actions={
          <div className="share-key">
            <span><b />{t.hostUsed}</span>
            <span><i />{t.hostGiven}</span>
          </div>
        }
        flush
      >
        {storages.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : storages.data ? (
          <StorageTable storages={storages.data} />
        ) : (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(storages.error)}</Alert>
          </div>
        )}
      </Card>

      <Card title={t.adminChecks} flush>
        {preflight.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : preflight.isError ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(preflight.error)}</Alert>
          </div>
        ) : (
          <TableWrap>
            <table className="table">
              <thead>
                <tr>
                  <th>{t.adminCheckItem}</th>
                  <th>{t.status}</th>
                  <th>{t.adminCheckValue}</th>
                </tr>
              </thead>
              <tbody>
                {(preflight.data?.checks ?? []).map((check) => (
                  <tr key={check.name}>
                    <td className="mono">{check.name}</td>
                    <td>
                      <Badge tone={statusTone(check.status)} dot>
                        {statusText(check.status)}
                      </Badge>
                    </td>
                    <td className="muted" style={{ overflowWrap: "anywhere" }}>
                      {check.message}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </TableWrap>
        )}
      </Card>

      {backupsOn && <BackupStoreCard />}
    </>
  );
}

// Totals counts only hosts that VMs can start on: what is left on the others is of no use.
function Totals({ hosts, storages }: { hosts: Host[]; storages?: Storage[] }) {
  const { t } = useI18n();
  const able = hosts.filter((host) => !host.whyNoVms);
  const known = able.every((host) => host.load);
  const sum = (of: (host: Host) => number) => able.reduce((total, host) => total + of(host), 0);
  const vcpus = sum((host) => host.load?.vcpus ?? 0);
  const cores = sum((host) => host.cores);
  const memory = sum((host) => host.memoryBytes);
  const givenMemory = sum((host) => host.load?.memoryBytes ?? 0);
  return (
    <div className="stat-grid">
      <div className="stat">
        <span className="stat-label">{t.host}</span>
        <span className="stat-value">
          {hosts.filter((host) => host.status === "Ready").length} <small>{fill(t.hostsReady, { n: hosts.length })}</small>
        </span>
        <span className="stat-note">{fill(t.hostsRunVms, { n: able.length })}</span>
      </div>
      <div className="stat">
        <span className="stat-label">{t.hostCpuGiven}</span>
        <span className="stat-value">
          {known ? vcpus : "—"} <small>{known ? "vCPU" : t.statusUnknown}</small>
        </span>
        <span className="stat-note">{fill(t.hostCores, { n: cores })}</span>
      </div>
      <div className="stat">
        <span className="stat-label">{t.hostMemoryFree}</span>
        <span className="stat-value">
          {known ? formatBytes(sum((host) => host.freeMemoryBytes)) : "—"} {!known && <small>{t.statusUnknown}</small>}
        </span>
        {known && (
          <>
            <span className="stat-note">{`${t.hostGiven} ${formatBytes(givenMemory)} / ${formatBytes(memory)}`}</span>
            <span className="stat-note">{fill(t.hostMemoryLargest, { size: formatBytes(Math.max(0, ...able.map((host) => host.freeMemoryBytes))) })}</span>
          </>
        )}
      </div>
      {storages && storages.length > 0 && <StorageStat storages={storages} />}
    </div>
  );
}

function HostTable({ hosts }: { hosts: Host[] }) {
  const { t, language } = useI18n();
  const used = (amount: number | null | undefined, text: (amount: number) => string) => `${t.hostUsed} ${amount == null ? t.statusUnknown : text(amount)}`;
  const given = (host: Host, text: (load: NonNullable<Host["load"]>) => string) => `${t.hostGiven} ${host.load ? text(host.load) : t.statusUnknown}`;
  return (
    <TableWrap>
      <table className="table">
        <thead>
          <tr>
            <th>{t.name}</th>
            <th>{t.status}</th>
            <th>{t.hostRunsVms}</th>
            <th>CPU</th>
            <th>{t.memory}</th>
            <th>{t.hostDisk}</th>
            <th>{t.navVMs}</th>
          </tr>
        </thead>
        <tbody>
          {hosts.map((host) => (
            <tr key={host.name}>
              <td>
                <Link to={hostPath(host.name)}>{host.name}</Link>
              </td>
              <td>
                <div className="cell-main">
                  <HostBadges host={host} />
                  {host.status === "NoAnswer" && host.heardAt && <span className="cell-sub">{fill(t.hostSince, { time: since(host.heardAt, language) })}</span>}
                </div>
              </td>
              <td>
                {host.whyNoVms ? (
                  <div className="cell-main">
                    {t.hostRunsNot}
                    <span className="cell-sub">{whyNoVms(host, t)}</span>
                  </div>
                ) : (
                  t.hostRuns
                )}
              </td>
              <td>
                <Share used={host.usage?.cpuPercent} all={100}>
                  <div>{used(host.usage?.cpuPercent, (n) => `${Math.round(n)}%`)}</div>
                  <span className="cell-sub">{`${given(host, (load) => `${load.vcpus} vCPU`)} · ${fill(t.hostCores, { n: host.cores })}`}</span>
                </Share>
              </td>
              <td>
                <Share used={host.usage?.memoryBytes} given={host.load?.memoryBytes} all={host.usage?.memoryTotalBytes ?? host.memoryBytes}>
                  <div>{used(host.usage?.memoryBytes, (n) => `${formatBytes(n)} / ${formatBytes(host.usage?.memoryTotalBytes ?? host.memoryBytes)}`)}</div>
                  <span className="cell-sub">{given(host, (load) => `${formatBytes(load.memoryBytes)} / ${formatBytes(host.memoryBytes)}`)}</span>
                </Share>
              </td>
              <td>
                <Share used={host.usage?.diskBytes} all={host.usage?.diskTotalBytes}>
                  {used(host.usage?.diskBytes, (n) => `${formatBytes(n)} / ${formatBytes(host.usage?.diskTotalBytes ?? 0)}`)}
                </Share>
              </td>
              <td>{host.load?.vms ?? t.statusUnknown}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </TableWrap>
  );
}

// BackupStoreCard shows the backup store: where it is, how full, when it was last checked, and whether its work is stuck.
function BackupStoreCard() {
  const { t, language, errorText } = useI18n();
  const store = useQuery({ queryKey: keys.backupStore, queryFn: ({ signal }) => api.admin.backupStore(signal), refetchInterval: 30000 });
  const view = store.data;
  const storage = { same: t.backupStorageSame, other: t.backupStorageOther, unknown: t.backupStorageUnknown };
  return (
    <Card title={t.backupStoreCard}>
      {store.isLoading ? (
        <Spinner label={t.loading} />
      ) : !view ? (
        <Alert tone="error">{errorText(store.error)}</Alert>
      ) : (
        <div className="stack">
        <StaleAlert query={store} />
        <DescriptionList
          items={[
            { label: t.backupStoreKind, value: storage[view.storage] ?? view.storage },
            {
              label: t.backupStoreState,
              value: (
                <Badge tone={view.known ? "success" : "warning"} dot>
                  {view.known ? t.backupStoreReady : t.backupStoreNotChecked}
                </Badge>
              ),
            },
            ...(view.checkError ? [{ label: t.backupStoreError, value: <span style={{ overflowWrap: "anywhere" }}>{view.checkError}</span> }] : []),
            {
              label: t.backupStoreSpace,
              value: view.totalBytes ? fill(t.backupStoreSpaceOf, { free: formatBytes(view.freeBytes ?? 0), total: formatBytes(view.totalBytes) }) : "—",
            },
            { label: t.backupStoreReadLimit, value: view.readMiBps ? `${view.readMiBps} MiB/s` : "—" },
            { label: t.backupStoreWaiting, value: view.waiting === undefined ? "—" : fill(t.backupStoreWaitingCount, { n: view.waiting }) },
            { label: t.backupStoreChecked, value: view.checkedAt ? formatDateTime(view.checkedAt, language) : "—" },
            {
              label: t.backupStoreLine,
              value: view.stuck ? (
                <Badge tone="error" dot>
                  {fill(t.backupStoreStuckSince, { since: view.stuckSince ? formatDateTime(view.stuckSince, language) : "—" })}
                </Badge>
              ) : (
                t.backupStoreFlowing
              ),
            },
          ]}
        />
        </div>
      )}
    </Card>
  );
}
