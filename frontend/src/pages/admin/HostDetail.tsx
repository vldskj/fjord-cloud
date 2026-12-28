import { useQuery } from "@tanstack/react-query";
import { Link, useParams } from "react-router";
import { api } from "../../api";
import type { Host, HostUsage } from "../../api";
import { projectPath } from "../../app/Layout";
import { keys, LIST_REFRESH_MS } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { statusTone, useI18n } from "../../i18n";
import type { Messages } from "../../i18n";
import { Alert, Badge, Card, DescriptionList, Empty, PageHeader, Spinner } from "../../ui";
import { StaleAlert } from "../listParts";
import { UsageCharts } from "../vmMonitoringTab";
import type { Chart } from "../vmMonitoringTab";
import { HostBadges, HostDown, whyNoVms } from "./hostParts";

function chartsOf(host: Host, usage: HostUsage | undefined, t: Messages): Chart[] {
  const percent = (value: number) => `${Math.round(value)}%`;
  const amount = (title: string, measure: string, total?: number): Chart => ({
    title, max: total || undefined, tick: formatBytes, of: total ? fill(t.usageOf, { total: formatBytes(total) }) : undefined, lines: [{ measure, name: title, format: formatBytes }],
  });
  return [
    { title: "CPU", max: 100, tick: percent, of: fill(t.hostCores, { n: host.cores }), lines: [{ measure: "cpuPercent", name: "CPU", format: percent }] },
    amount(t.memory, "memoryBytes", usage?.memoryTotalBytes),
    amount(t.hostDisk, "diskBytes", usage?.diskTotalBytes),
  ];
}

export function HostDetail() {
  const { t, language, statusText, errorText } = useI18n();
  const { hostName = "" } = useParams();
  const query = useQuery({ queryKey: keys.adminHost(hostName), queryFn: ({ signal }) => api.admin.host(hostName, signal), refetchInterval: LIST_REFRESH_MS });
  const crumbs = [{ label: t.adminClusterTitle, to: "/admin/cluster" }, { label: hostName }];
  if (query.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const host = query.data;
  if (!host) {
    return (
      <>
        <PageHeader title={hostName} crumbs={crumbs} />
        <Alert tone="error">{errorText(query.error)}</Alert>
      </>
    );
  }
  const vms = host.virtualMachines;
  return (
    <>
      <PageHeader title={host.name} crumbs={crumbs} badge={<HostBadges host={host} />} />
      <StaleAlert query={query} />
      <HostDown host={host} />
      <UsageCharts
        queryKey={[...keys.adminHost(hostName), "usage"]}
        load={(range, signal) => api.admin.hostUsage(hostName, range, signal)}
        charts={(usage) => chartsOf(host, usage, t)}
        off={t.hostNoAnswer}
      />
      <Card
        title={
          <>
            {t.navVMs} {!host.virtualMachinesUnread && <span className="list-card-count">({vms.length})</span>}
          </>
        }
        flush
      >
        {host.virtualMachinesUnread ? (
          <Empty title={t.loadFailed} />
        ) : vms.length === 0 ? (
          <Empty title={t.hostNoVms} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.name}</th>
                  <th>{t.detailProject}</th>
                  <th>{t.status}</th>
                  <th>{t.vcpu}</th>
                  <th>{t.memory}</th>
                </tr>
              </thead>
              <tbody>
                {vms.map((vm) => (
                  <tr key={vm.id}>
                    <td>
                      <div className="cell-main">
                        <span className="row">
                          {/* One that the database does not know has no page. */}
                          {vm.projectName ? (
                            <Link to={projectPath(vm.projectId, vm.clusterId ? `kubernetes/${vm.clusterId}` : `vms/${vm.id}`)}>{vm.name}</Link>
                          ) : (
                            vm.name
                          )}
                          {vm.clusterId && <Badge>{t.hostWorker}</Badge>}
                        </span>
                        {vm.clusterId && vm.name !== vm.id && <span className="cell-sub mono">{vm.id}</span>}
                      </div>
                    </td>
                    <td>{vm.projectName || vm.projectId || "—"}</td>
                    <td>
                      <Badge tone={statusTone(vm.status)} dot>
                        {statusText(vm.status)}
                      </Badge>
                    </td>
                    <td>{vm.vcpus}</td>
                    <td>{formatBytes(vm.memoryBytes)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      <Card title={t.detailEssentials}>
        <DescriptionList
          items={[
            { label: t.hostRunsVms, value: host.whyNoVms ? `${t.hostRunsNot} (${whyNoVms(host, t)})` : t.hostRuns },
            { label: t.hostGiven, value: host.load ? `${host.load.vcpus} vCPU, ${formatBytes(host.load.memoryBytes)}` : t.statusUnknown },
            { label: "CPU", value: fill(t.hostCores, { n: host.cores }) },
            { label: t.memory, value: formatBytes(host.memoryBytes) },
            { label: t.hostHeardAt, value: host.heardAt ? formatDateTime(host.heardAt, language, true) : t.statusUnknown },
            { label: t.hostOs, value: host.os },
            { label: t.hostKubernetes, value: <span className="mono">{host.kubernetesVersion}</span> },
          ]}
        />
      </Card>
    </>
  );
}
