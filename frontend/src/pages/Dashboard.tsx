import { AlertCircle, Image as ImageIcon, Loader, Network, Plus } from "lucide-react";
import { Link, useNavigate } from "react-router";
import { projectPath, useProject } from "../app/Layout";
import { machineTypeMap, machineTypeName, isVMBusy, useAllMachineTypes, useContainers, useContainersOn, useImages, useNetworks, useAllSubnets, useSnapshots, useSnapshotsOn, useVMs, useVolumes } from "../app/queries";
import { fill, formatBytes, formatRelative } from "../format";
import { statusTone, useI18n } from "../i18n";
import { Alert, Badge, Button, Card, Empty, PageHeader, Spinner } from "../ui";
import { limited, QuotaList, useProjectUsage } from "./quotaParts";

export function Dashboard() {
  const { t, language, statusText, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const navigate = useNavigate();
  const vms = useVMs(projectId);
  const images = useImages(projectId);
  const networks = useNetworks(projectId);
  const subnets = useAllSubnets(projectId, networks.data);
  const machineTypes = machineTypeMap(useAllMachineTypes().data);
  const volumes = useVolumes(projectId);
  const volumeBytes = (volumes.data ?? []).reduce((sum, v) => sum + v.sizeBytes, 0);
  const containersOn = useContainersOn();
  const containers = useContainers(projectId);
  const snapshotsOn = useSnapshotsOn();
  const snapshots = useSnapshots(projectId, snapshotsOn);
  const storedBytes = (snapshots.data ?? []).reduce((sum, s) => sum + (s.storedBytes ?? 0), 0);

  const allocated = useProjectUsage(projectId);

  const loadError =
    [allocated, vms, images, networks, volumes, ...(containersOn ? [containers] : []), ...(snapshotsOn ? [snapshots] : [])].find((query) => query.isError)?.error ??
    subnets.error;
  // A list that did not load is not an empty one.
  const known = (query: { data?: unknown }, text: string) => (query.data === undefined ? "—" : text);

  const list = vms.data ?? [];
  const running = list.filter((vm) => vm.status === "Running");
  const stopped = list.filter((vm) => vm.status === "Stopped");
  const attention = list.filter((vm) => vm.status === "Failed" || vm.status === "Missing" || vm.status === "Paused" || isVMBusy(vm.status));
  // A paused or stopping VM still holds its CPUs and memory.
  const up = list.filter((vm) => vm.status === "Running" || vm.status === "Paused" || vm.status === "Stopping");
  const cpu = up.reduce((sum, vm) => sum + vm.cpu, 0);
  const memory = up.reduce((sum, vm) => sum + vm.memoryBytes, 0);
  const disk = list.reduce((sum, vm) => sum + vm.rootDiskBytes, 0);
  const subnetCount = [...subnets.byNetwork.values()].reduce((sum, items) => sum + items.length, 0);
  const projectImages = (images.data ?? []).filter((image) => image.scope === "project");
  const imageNames = new Map((images.data ?? []).map((image) => [image.id, image.name]));
  const names = (items: typeof list) => items.map((vm) => vm.name).join(" · ");

  // Counts of a status mean nothing while the status of some is not known.
  const statuses = list.some((vm) => vm.status === "Unknown") ? { ...vms, data: undefined } : vms;

  const stats = [
    { label: t.dashTotalVMs, count: list.length, note: projectName, color: "var(--c-text-3)", to: "vms", query: vms },
    { label: t.dashRunning, count: running.length, note: names(running), color: "var(--c-success)", to: "vms", query: statuses },
    { label: t.dashStopped, count: stopped.length, note: names(stopped), color: "var(--c-border-strong)", to: "vms", query: statuses },
    { label: t.dashAttention, count: attention.length, note: names(attention), color: "var(--c-error)", to: "vms", query: statuses },
    ...(containersOn
      ? [
          {
            label: t.navContainers,
            count: containers.data?.length ?? 0,
            note: `${t.ctrStatusRunning} ${containers.data?.some((c) => c.status === "Unknown") ? "—" : (containers.data ?? []).filter((c) => c.status === "Running").length}`,
            color: "var(--c-info)",
            to: "containers",
            query: containers,
          },
        ]
      : []),
    {
      label: t.dashVolumes,
      count: volumes.data?.length ?? 0,
      note: fill(t.dashVolumesNote, { size: formatBytes(volumeBytes) }),
      color: "var(--c-info)",
      to: "volumes",
      query: volumes,
    },
    ...(snapshotsOn
      ? [
          {
            label: t.navSnapshots,
            count: snapshots.data?.length ?? 0,
            note: fill(t.dashSnapshotsNote, { size: snapshots.data?.some((s) => s.stateUnread) ? "—" : formatBytes(storedBytes) }),
            color: "var(--c-info)",
            to: "snapshots",
            query: snapshots,
          },
        ]
      : []),
  ];

  const recent = [
    ...list.map((vm) => ({
      key: `vm-${vm.id}`,
      name: vm.name,
      kind: t.kindVM,
      status: vm.status,
      createdAt: vm.createdAt,
      to: projectPath(projectId, `vms/${vm.id}`),
    })),
    ...(networks.data ?? []).map((network) => ({
      key: `vpc-${network.id}`,
      name: network.name,
      kind: t.kindVPC,
      status: network.status,
      createdAt: network.createdAt,
      to: projectPath(projectId, `vpcs/${network.id}`),
    })),
    ...projectImages.map((image) => ({
      key: `img-${image.id}`,
      name: image.name,
      kind: t.kindImage,
      status: image.status,
      createdAt: image.createdAt,
      to: projectPath(projectId, "images"),
    })),
  ]
    .sort((a, b) => b.createdAt.localeCompare(a.createdAt))
    .slice(0, 6);

  const pending = (loading: boolean) => (loading ? <Spinner label={t.loading} /> : t.loadFailed);

  return (
    <>
      <PageHeader
        title={t.navDashboard}
        subtitle={fill(t.dashSubtitle, { project: projectName })}
        actions={
          <>
            <Button icon={ImageIcon} onClick={() => navigate(projectPath(projectId, "images"))}>
              {t.imgRegister}
            </Button>
            <Button icon={Network} onClick={() => navigate(projectPath(projectId, "vpcs"))}>
              {t.vpcCreate}
            </Button>
            <Button variant="primary" icon={Plus} onClick={() => navigate(projectPath(projectId, "vms/new"))}>
              {t.vmCreate}
            </Button>
          </>
        }
      />

      {loadError && <Alert tone="error">{errorText(loadError)}</Alert>}

      <section className="stat-grid" aria-label={t.navVMs}>
        {stats.map((stat) => (
          <Link key={stat.label} to={projectPath(projectId, stat.to)} className="stat">
            <span className="stat-label">
              <span className="stat-dot" style={{ background: stat.color }} aria-hidden />
              {stat.label}
            </span>
            <span className="stat-value">{stat.query.isLoading ? "–" : known(stat.query, String(stat.count))}</span>
            <span className="stat-note" title={stat.query.data ? stat.note : undefined}>
              {(stat.query.data && stat.note) || " "}
            </span>
          </Link>
        ))}
      </section>

      <div className="grid-2">
        <Card
          title={t.dashAttentionTitle}
          actions={attention.length > 0 && <Badge tone="error">{attention.length}</Badge>}
          flush
        >
          {attention.length === 0 ? (
            <Empty title={statuses !== vms ? t.vmStatusUnknown : vms.data ? t.dashAttentionEmpty : pending(vms.isLoading)} />
          ) : (
            <ul className="attention-list">
              {attention.map((vm) => {
                const failed = vm.status === "Failed" || vm.status === "Missing";
                return (
                  <li key={vm.id}>
                    {failed ? (
                      <AlertCircle size={20} color="var(--c-error)" aria-hidden />
                    ) : (
                      <Loader size={20} color="var(--c-info)" aria-hidden />
                    )}
                    <div className="cell-main" style={{ flex: 1 }}>
                      <span className="row">
                        <Link to={projectPath(projectId, `vms/${vm.id}`)}>{vm.name}</Link>
                        <Badge tone={statusTone(vm.status)} dot>
                          {statusText(vm.status)}
                        </Badge>
                      </span>
                      <span className="cell-sub">
                        {imageNames.get(vm.imageId) ?? vm.imageId} · {machineTypeName(vm, machineTypes, t.vmCustomSize)} · {formatRelative(vm.createdAt, language)}
                      </span>
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </Card>

        <Card title={t.dashUsage} actions={allocated.data && limited(t, allocated.data.quota).length === 0 && <Badge>{t.dashQuotaUnset}</Badge>}>
          <div className="usage-grid">
            <Usage label={t.vcpu} value={known(vms, String(cpu))} note={t.dashUsageRunning} />
            <Usage label={t.memory} value={known(vms, formatBytes(memory))} note={t.dashUsageRunning} />
            <Usage label={t.disk} value={known(vms, formatBytes(disk))} note={vms.data ? fill(t.dashUsageDisks, { n: list.length }) : ""} />
            <Usage label={t.kindVPC} value={known(networks, String(networks.data?.length))} note={networks.data && !subnets.loading && !subnets.error ? fill(t.dashUsageSubnets, { n: subnetCount }) : ""} />
            <Usage label={t.navImages} value={known(images, String(projectImages.length))} note={t.dashUsageImages} />
          </div>
          {allocated.data && limited(t, allocated.data.quota).length > 0 && (
            <section className="quota-section">
              <h3>{t.quotaUsageTitle}</h3>
              <QuotaList {...allocated.data} />
            </section>
          )}
        </Card>
      </div>

      <Card title={t.dashRecent} actions={<Link to={projectPath(projectId, "vms")}>{t.viewAll}</Link>} flush>
        {recent.length === 0 ? (
          <Empty title={vms.data && networks.data && images.data ? t.vmEmpty : pending(vms.isLoading || networks.isLoading || images.isLoading)} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.name}</th>
                  <th>{t.kind}</th>
                  <th>{t.status}</th>
                  <th>{t.created}</th>
                </tr>
              </thead>
              <tbody>
                {recent.map((item) => (
                  <tr key={item.key}>
                    <td>
                      <Link to={item.to}>{item.name}</Link>
                    </td>
                    <td className="muted">{item.kind}</td>
                    <td>
                      <Badge tone={statusTone(item.status)} dot>
                        {statusText(item.status)}
                      </Badge>
                    </td>
                    <td className="muted">{formatRelative(item.createdAt, language)}</td>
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

function Usage({ label, value, note }: { label: string; value: string; note: string }) {
  return (
    <div className="cell-main">
      <span className="cell-sub">{label}</span>
      <span className="usage-value">{value}</span>
      <span className="cell-sub">{note}</span>
    </div>
  );
}
