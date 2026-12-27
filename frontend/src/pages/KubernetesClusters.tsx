import { Boxes, Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link, useNavigate } from "react-router";
import { ApiError } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { machineTypeName, useAllMachineTypes, useKubernetesClusters, useKubernetesOn, useVPCNetworking } from "../app/queries";
import { fill } from "../format";
import { useI18n } from "../i18n";
import { Alert, Breadcrumbs, Button, Empty, Input, ListCard, Select, Spinner, useSelection } from "../ui";
import { certificatesText, clusterFailure, ClusterStatus, clusterStatuses, clusterStatusText, DeleteClustersDialog, useRefreshClusters, waitsForRoom, workersText } from "./kubernetesParts";
import { useDeleteFailureText, StaleAlert } from "./listParts";
import { NetworkingOffNotice } from "./networkingOff";

// KubernetesClusters lists the project's Kubernetes clusters.
export function KubernetesClusters() {
  const { t, language, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const networking = useVPCNetworking();
  const on = useKubernetesOn();
  const navigate = useNavigate();
  const clusters = useKubernetesClusters(projectId);
  const machineTypes = useAllMachineTypes();
  const refresh = useRefreshClusters(projectId);
  const failureText = useDeleteFailureText();
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("");
  const [deleting, setDeleting] = useState(false);
  const [error, setError] = useState("");

  // The notice above says so already.
  const unsupported = on === false && clusters.error instanceof ApiError && clusters.error.code === "KUBERNETES_UNAVAILABLE";
  const all = clusters.data ?? [];
  const query = search.trim().toLowerCase();
  const visible = all.filter((k) => (status === "" || k.status === status) && (query === "" || `${k.name} ${k.privateIp}`.toLowerCase().includes(query)));
  const selection = useSelection(visible, (k) => k.id);
  const { picked } = selection;

  return (
    <>
      <Breadcrumbs crumbs={[{ label: projectName, to: projectPath(projectId) }, { label: t.kindClusters }]} />
      {!networking ? <NetworkingOffNotice /> : on === false && <Alert tone="warning">{t.k8sOff}</Alert>}
      {error && <Alert tone="error">{error}</Alert>}
      <StaleAlert query={clusters} />
      {all.some((k) => k.stateUnread) && <Alert tone="warning" title={t.loadStale} />}
      <ListCard
        title={t.kindClusters}
        count={clusters.data ? all.length : undefined}
        actions={
          <>
            <Button
              icon={Trash2}
              disabled={picked.length === 0}
              onClick={() => {
                setError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button variant="primary" icon={Plus} disabled={!networking || !on} onClick={() => navigate(projectPath(projectId, "kubernetes/new"))}>
              {t.k8sCreate}
            </Button>
          </>
        }
        filters={
          <>
            <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
              <Search size={16} className="muted" aria-hidden />
              <Input type="search" aria-label={t.k8sSearch} placeholder={t.k8sSearch} value={search} onChange={(event) => setSearch(event.target.value)} />
            </div>
            <Select className="input select toolbar-filter" aria-label={t.ctrStatusFilter} value={status} onChange={(event) => setStatus(event.target.value)}>
              <option value="">{t.ctrAllStatuses}</option>
              {clusterStatuses.map((item) => (
                <option key={item} value={item}>
                  {clusterStatusText(t, item)}
                </option>
              ))}
            </Select>
          </>
        }
        selected={picked.length > 0 ? fill(t.selectedCount, { n: picked.length }) : undefined}
      >
        {clusters.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : clusters.isError && !clusters.data && !unsupported ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(clusters.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty icon={Boxes} title={t.k8sEmpty} />
        ) : visible.length === 0 ? (
          <Empty title={t.noMatch} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input type="checkbox" aria-label={t.vmSelectAll} checked={selection.allPicked} onChange={selection.toggleAll} />
                  </th>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th>{t.k8sVersion}</th>
                  <th>{t.k8sWorkers}</th>
                  <th>{t.vmMachineType}</th>
                  <th>{t.detailSubnet}</th>
                  <th>{t.k8sApiAddress}</th>
                </tr>
              </thead>
              <tbody>
                {visible.map((k) => {
                  const why = clusterFailure(t, k)?.title ?? (k.maintenance ? t.k8sMaintenance : k.storage === "FULL" ? t.k8sFull : k.workersWait === "IMAGE_FAILED" ? t.k8sImageFailed : waitsForRoom(k) ? t.k8sNoCapacityShort : k.certificates ? certificatesText(t, language, k.certificates) : "");
                  return (
                    <tr key={k.id} className={selection.isPicked(k) ? "is-selected" : undefined}>
                      <td className="col-check">
                        <input
                          type="checkbox"
                          aria-label={fill(t.vmSelect, { name: k.name })}
                          checked={selection.isPicked(k)}
                          onChange={() => selection.toggle(k)}
                        />
                      </td>
                      <td>
                        <Link to={projectPath(projectId, `kubernetes/${k.id}`)}>{k.name}</Link>
                      </td>
                      <td>
                        <div className="cell-main">
                          <span>
                            <ClusterStatus status={k.status} />
                          </span>
                          {why && <span className="cell-sub">{why}</span>}
                        </div>
                      </td>
                      <td className="mono">{k.version}</td>
                      <td className="cell-nowrap">{workersText(t, k)}</td>
                      <td>{machineTypeName(k, machineTypes, t)}</td>
                      <td>
                        <Link to={projectPath(projectId, `vpcs/${k.networkId}`)}>{k.networkName}</Link> / {k.subnetName}
                      </td>
                      <td className="mono">{k.privateIp}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </ListCard>
      {deleting && (
        <DeleteClustersDialog
          projectId={projectId}
          clusters={picked}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setError(failureText(failures));
            setDeleting(false);
            selection.clear();
            refresh();
          }}
        />
      )}
    </>
  );
}
