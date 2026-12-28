import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { Link, useParams } from "react-router";
import { api } from "../../api";
import type { Host, HostUsage } from "../../api";
import { projectPath } from "../../app/Layout";
import { BUSY_REFRESH_MS, keys, LIST_REFRESH_MS } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { statusTone, useI18n } from "../../i18n";
import type { Messages } from "../../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Spinner, TableWrap, useSelection } from "../../ui";
import { StaleAlert } from "../listParts";
import { UsageCharts } from "../vmMonitoringTab";
import type { Chart } from "../vmMonitoringTab";
import { HostBadges, HostDown, whyNoVms } from "./hostParts";
import { MoveDialog, MovesNotLoaded, MoveState, RecentMoves, useMoves } from "./moves";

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
  const moves = useMoves(hostName);
  const query = useQuery({
    queryKey: keys.adminHost(hostName),
    queryFn: ({ signal }) => api.admin.host(hostName, signal),
    refetchInterval: moves.busy ? BUSY_REFRESH_MS : LIST_REFRESH_MS,
  });
  const [moving, setMoving] = useState(false);
  // What can be checked: a VM that runs, that the database knows, and that is not on its way already.
  const choosable = (query.data?.virtualMachines ?? []).filter(
    (vm) => moves.on && vm.status === "Running" && vm.projectName && !vm.clusterId && !moves.under(vm.id),
  );
  const selection = useSelection(choosable, (vm) => vm.id);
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
      <MovesNotLoaded moves={moves} />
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
        actions={
          moves.on && (
            <>
              {selection.picked.length > 0 && <span className="muted small">{fill(t.selectedCount, { n: selection.picked.length })}</span>}
              <Button disabled={selection.picked.length === 0} onClick={() => setMoving(true)}>
                {t.move}
              </Button>
            </>
          )
        }
        flush
      >
        {host.virtualMachinesUnread ? (
          <Empty title={t.loadFailed} />
        ) : vms.length === 0 ? (
          <Empty title={t.hostNoVms} />
        ) : (
          <TableWrap>
            <table className="table">
              <thead>
                <tr>
                  {moves.on && (
                    <th className="col-check">
                      <input type="checkbox" aria-label={t.vmSelectAll} checked={selection.allPicked} disabled={choosable.length === 0} onChange={selection.toggleAll} />
                    </th>
                  )}
                  <th>{t.name}</th>
                  <th>{t.detailProject}</th>
                  <th>{t.status}</th>
                  <th>{t.vcpu}</th>
                  <th>{t.memory}</th>
                  {moves.on && <th>{t.move}</th>}
                </tr>
              </thead>
              <tbody>
                {vms.map((vm) => (
                  <tr key={vm.id} className={selection.isPicked(vm) && choosable.includes(vm) ? "is-selected" : undefined}>
                    {moves.on && (
                      <td className="col-check">
                        <input
                          type="checkbox"
                          aria-label={fill(t.vmSelect, { name: vm.name })}
                          checked={selection.isPicked(vm) && choosable.includes(vm)}
                          disabled={!choosable.includes(vm)}
                          onChange={() => selection.toggle(vm)}
                        />
                      </td>
                    )}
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
                    {moves.on && (
                      <td>
                        <MoveState moves={moves} vmId={vm.id} hostDown={host.status === "NoAnswer"} />
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </TableWrap>
        )}
      </Card>
      <RecentMoves moves={moves} listed={vms} />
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
      {moving && (
        <MoveDialog
          host={host.name}
          vms={selection.picked}
          onClose={(moved) => {
            setMoving(false);
            if (moved) {
              selection.clear();
            }
          }}
        />
      )}
    </>
  );
}
