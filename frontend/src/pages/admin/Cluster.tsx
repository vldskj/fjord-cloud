import { useQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { Link } from "react-router";
import { api } from "../../api";
import type { Host } from "../../api";
import { keys, LIST_REFRESH_MS } from "../../app/queries";
import { fill, formatBytes } from "../../format";
import { statusTone, useI18n } from "../../i18n";
import { Alert, Badge, Button, Card, Empty, PageHeader, Spinner } from "../../ui";
import { StaleAlert } from "../listParts";
import { HostBadges, HostDown, hostPath, Share, since, whyNoVms } from "./hostParts";

export function Cluster() {
  const { t, statusText, errorText } = useI18n();
  const preflight = useQuery({ queryKey: keys.preflight, queryFn: ({ signal }) => api.preflight(signal), refetchInterval: LIST_REFRESH_MS });
  const hosts = useQuery({ queryKey: keys.adminHosts, queryFn: ({ signal }) => api.admin.hosts(signal), refetchInterval: LIST_REFRESH_MS });

  return (
    <>
      <PageHeader
        title={t.adminClusterTitle}
        badge={
          preflight.data && (
            <Badge tone={statusTone(preflight.data.status)} dot>
              {statusText(preflight.data.status)}
            </Badge>
          )
        }
        actions={
          <Button icon={RefreshCw} loading={preflight.isFetching || hosts.isFetching} onClick={() => void Promise.all([preflight.refetch(), hosts.refetch()])}>
            {t.adminRecheck}
          </Button>
        }
      />

      <StaleAlert query={hosts} />
      {hosts.data?.map((host) => <HostDown key={host.name} host={host} />)}
      {hosts.data && <Totals hosts={hosts.data} />}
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
          <HostTable hosts={hosts.data} />
        ) : (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(hosts.error)}</Alert>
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
          <div className="table-wrap">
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
          </div>
        )}
      </Card>
    </>
  );
}

// Totals counts only hosts that VMs can start on: what is left on the others is of no use.
function Totals({ hosts }: { hosts: Host[] }) {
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
            <Share given={givenMemory} all={memory}>
              {`${t.hostGiven} ${formatBytes(givenMemory)} / ${formatBytes(memory)}`}
            </Share>
            <span className="stat-note">{fill(t.hostMemoryLargest, { size: formatBytes(Math.max(0, ...able.map((host) => host.freeMemoryBytes))) })}</span>
          </>
        )}
      </div>
    </div>
  );
}

function HostTable({ hosts }: { hosts: Host[] }) {
  const { t, language } = useI18n();
  return (
    <div className="table-wrap">
      <table className="table">
        <thead>
          <tr>
            <th>{t.name}</th>
            <th>{t.status}</th>
            <th>{t.hostRunsVms}</th>
            <th>{t.hostCpuGiven}</th>
            <th>{t.hostMemoryGiven}</th>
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
                <div className="cell-main">
                  {host.load ? `${host.load.vcpus} vCPU` : t.statusUnknown}
                  <span className="cell-sub">{fill(t.hostCores, { n: host.cores })}</span>
                </div>
              </td>
              <td>
                {host.load ? (
                  <Share given={host.load.memoryBytes} all={host.memoryBytes}>
                    {`${formatBytes(host.load.memoryBytes)} / ${formatBytes(host.memoryBytes)}`}
                  </Share>
                ) : (
                  t.statusUnknown
                )}
              </td>
              <td>{host.load?.vms ?? t.statusUnknown}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
