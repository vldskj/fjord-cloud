import { useMutation } from "@tanstack/react-query";
import { Download, Trash2 } from "lucide-react";
import type { FormEvent } from "react";
import { useState } from "react";
import { Link, useNavigate, useParams } from "react-router";
import { api } from "../api";
import type { KubernetesCluster } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useSession } from "../app/session";
import { machineTypeName, useAllMachineTypes, useKubernetesCluster, useKubernetesVersions } from "../app/queries";
import { fill, formatBytes, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { Alert, Button, Card, DescriptionList, Empty, Field, Input, Modal, PageHeader, Select, Spinner } from "../ui";
import {
  clusterFailure,
  ClusterStatus,
  DeleteClustersDialog,
  isApiDown,
  KubeconfigDialog,
  MyKubeconfig,
  RevokeAllDialog,
  StuckAccess,
  upgradesOf,
  useRefreshClusters,
  waitsForRoom,
  certificatesText,
  workerCountOf,
  workerSizeText,
  WorkerStatus,
} from "./kubernetesParts";
import { StaleAlert, useDeleteFailureText } from "./listParts";

// The same for every cluster; the API has them in domain/kubernetes_cluster.go.
const POD_RANGE = "100.112.0.0/16";
const SERVICE_RANGE = "100.113.0.0/16";
// kubevirt/kubernetes_storage.go sets it, and a test there compares.
const STORAGE_MIB = 128;

export function KubernetesDetail() {
  const id = useParams().clusterId ?? "";
  return <ClusterPage key={id} id={id} />;
}

function ClusterPage({ id }: { id: string }) {
  const { t, language, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const { role } = useSession();
  const navigate = useNavigate();
  const detail = useKubernetesCluster(projectId, id);
  const versions = useKubernetesVersions();
  const machineTypes = useAllMachineTypes();
  const refresh = useRefreshClusters(projectId);
  const failureText = useDeleteFailureText();
  const [dialog, setDialog] = useState<"upgrade" | "count" | "kubeconfig" | "renew" | "revoke" | "delete">();
  const [failure, setFailure] = useState("");
  const k = detail.data;
  const close = () => setDialog(undefined);

  if (detail.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  if (!k) {
    return (
      <>
        <PageHeader crumbs={[{ label: t.kindClusters, to: projectPath(projectId, "kubernetes") }]} title={t.kindClusters} />
        <Alert tone="error">{detail.error ? errorText(detail.error) : t.k8sNotFound}</Alert>
      </>
    );
  }
  const problem = clusterFailure(t, k);
  const deleting = k.status === "Deleting";
  const upgrades = upgradesOf(k.version, versions);
  const typeName = machineTypeName(k, machineTypes, t);

  return (
    <>
      <PageHeader
        crumbs={[
          { label: projectName, to: projectPath(projectId) },
          { label: t.kindClusters, to: projectPath(projectId, "kubernetes") },
          { label: k.name },
        ]}
        title={k.name}
        badge={<ClusterStatus status={k.status} />}
        actions={
          <>
            <Button icon={Download} disabled={deleting || k.runningVersion === ""} onClick={() => setDialog("kubeconfig")}>
              {t.k8sKubeconfig}
            </Button>
            {role === "admin" && (
              <Button disabled={deleting} onClick={() => setDialog("revoke")}>
                {t.k8sRevokeAll}
              </Button>
            )}
            <Button
              variant="danger"
              icon={Trash2}
              disabled={deleting}
              onClick={() => {
                setFailure("");
                setDialog("delete");
              }}
            >
              {t.delete}
            </Button>
          </>
        }
      />
      <StaleAlert query={detail} />
      {k.stateUnread && <Alert tone="warning" title={t.loadStale} />}
      {failure && <Alert tone="error">{failure}</Alert>}
      {problem && (
        <Alert tone="error" title={problem.title}>
          {problem.body}
        </Alert>
      )}
      {k.maintenance && (
        <Alert tone="warning" title={t.k8sMaintenance}>
          {fill(deleting ? t.k8sMaintenanceDeleting : t.k8sMaintenanceBody, { since: formatDateTime(k.maintenance.since, language) })}
          {k.maintenance.script && <div>{fill(t.k8sMaintenanceScript, { script: k.maintenance.script })}</div>}
        </Alert>
      )}
      {!deleting && <StuckAccess clusters={[k]} />}
      {k.certificates && (
        <Alert tone="warning" title={certificatesText(t, language, k.certificates)}>
          {k.certificates.renewBy && t.k8sCertificatesBody}
        </Alert>
      )}
      {k.storage !== "" && (
        <Alert tone="warning" title={k.storage === "FULL" ? t.k8sFull : t.k8sNearlyFull}>
          {k.storage === "FULL" ? t.k8sFullBody : t.k8sNearlyFullBody}
        </Alert>
      )}
      {k.workersWait === "IMAGE" && (
        <Alert tone="info" title={t.k8sImage}>
          {t.k8sImageBody}
        </Alert>
      )}
      {k.workersWait === "IMAGE_FAILED" && (
        <Alert tone="warning" title={t.k8sImageFailed}>
          {t.k8sImageFailedBody}
        </Alert>
      )}
      {waitsForRoom(k) && !deleting && (
        <Alert tone="warning" title={t.k8sNoCapacity}>
          {t.k8sNoCapacityBody}
        </Alert>
      )}
      {k.workerCountChange === "any" && k.workers.some((w) => w.reason === "ALONE") && (
        <Alert tone="warning" title={t.k8sWorkerAlone}>
          {t.k8sWorkerAloneBody}
        </Alert>
      )}
      <Card title={t.vpcCreateBasics}>
        <DescriptionList
          items={[
            {
              label: t.k8sVersion,
              value: (
                <span className="row">
                  <span className="mono">{k.version}</span>
                  {upgrades.length > 0 && (
                    <Button size="sm" disabled={k.status !== "Running"} onClick={() => setDialog("upgrade")}>
                      {t.k8sUpgrade}
                    </Button>
                  )}
                </span>
              ),
            },
            { label: t.k8sApiAddress, value: <WithHint value={`https://${k.privateIp}:6443`} hint={t.k8sApiHint} /> },
            { label: t.k8sMine, value: <MyKubeconfig cluster={k} onRenew={() => setDialog("renew")} /> },
            {
              label: t.detailSubnet,
              value: (
                <>
                  <Link to={projectPath(projectId, `vpcs/${k.networkId}`)}>{k.networkName}</Link> / {k.subnetName}
                </>
              ),
            },
            { label: t.k8sPodRange, value: <WithHint value={POD_RANGE} hint={t.k8sPodRangeHint} /> },
            { label: t.k8sServiceRange, value: <span className="mono">{SERVICE_RANGE}</span> },
            { label: t.k8sStorage, value: <WithHint value={`${STORAGE_MIB} MiB`} hint={t.k8sStorageHint} /> },
            { label: t.ctrCreated, value: formatDateTime(k.createdAt, language) },
          ]}
        />
      </Card>
      <Card
        title={
          <span className="row">
            {t.k8sWorkers}
            <span className="muted small">
              {typeName} · {workerSizeText(k.workerSize)} · {fill(t.ctrDisk, { size: formatBytes(k.workerSize.rootDiskBytes) })}
            </span>
          </span>
        }
        actions={
          <>
            {k.workerCountChange !== "any" && !deleting && k.status !== "Unknown" && (
              <span className="muted small">{k.workerCountChange === "fewer" ? t.k8sCountFewer : t.k8sCountLocked}</span>
            )}
            <Button size="sm" disabled={k.workerCountChange === "none" || deleting} onClick={() => setDialog("count")}>
              {t.k8sCountTitle}
            </Button>
          </>
        }
        flush
      >
        {k.workers.length === 0 ? (
          <Empty title={k.workerCount === 0 || deleting ? t.k8sWorkersNone : fill(t.k8sWorkersReady, { n: k.workerCount, m: 0 })} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.name}</th>
                  <th>{t.status}</th>
                  <th>{t.k8sVersion}</th>
                  <th>{t.ctrCreated}</th>
                </tr>
              </thead>
              <tbody>
                {k.workers.map((w) => (
                  <tr key={w.id}>
                    <td className="mono">{w.id}</td>
                    <td>
                      <div className="cell-main">
                        <span>
                          <WorkerStatus status={w.status} unknown={isApiDown(k)} />
                        </span>
                        {w.reason === "NO_CAPACITY" && <span className="cell-sub">{t.k8sNoCapacityShort}</span>}
                      </div>
                    </td>
                    <td className="mono">{w.version}</td>
                    <td className="cell-nowrap">{formatDateTime(w.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      {dialog === "upgrade" && <UpgradeDialog projectId={projectId} k={k} upgrades={upgrades} onClose={close} />}
      {dialog === "count" && <WorkerCountDialog projectId={projectId} k={k} onClose={close} />}
      {(dialog === "kubeconfig" || dialog === "renew") && <KubeconfigDialog projectId={projectId} cluster={k} renew={dialog === "renew"} onClose={close} />}
      {dialog === "revoke" && <RevokeAllDialog projectId={projectId} cluster={k} onClose={close} />}
      {dialog === "delete" && (
        <DeleteClustersDialog
          projectId={projectId}
          clusters={[k]}
          onClose={close}
          onDone={(failures) => {
            setFailure(failureText(failures));
            close();
            refresh();
            if (failures.length === 0) {
              navigate(projectPath(projectId, "kubernetes"));
            }
          }}
        />
      )}
    </>
  );
}

function WithHint({ value, hint }: { value: string; hint: string }) {
  return (
    <span className="cell-main">
      <span className="mono" style={{ fontWeight: "inherit" }}>
        {value}
      </span>
      <span className="cell-sub">{hint}</span>
    </span>
  );
}

function UpgradeDialog({ projectId, k, upgrades: initial, onClose }: { projectId: string; k: KubernetesCluster; upgrades: string[]; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const refresh = useRefreshClusters(projectId);
  // As they were when it opened: a refresh behind it does not change what the user confirms.
  const [{ from, upgrades }] = useState({ from: k.version, upgrades: initial });
  const [version, setVersion] = useState(upgrades[0]);
  const save = useMutation({ mutationFn: () => api.upgradeKubernetesCluster(projectId, k.id, version), onSuccess: onClose, onSettled: refresh });
  return (
    <Modal
      title={t.k8sUpgradeTitle}
      onClose={() => !save.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={save.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()}>
            {t.k8sUpgrade}
          </Button>
        </>
      }
    >
      <div className="stack">
        {upgrades.length > 1 && (
          <Field label={t.k8sUpgradeTo}>
            {(id) => (
              <Select id={id} value={version} disabled={save.isPending} onChange={(event) => setVersion(event.target.value)}>
                {upgrades.map((item) => (
                  <option key={item}>{item}</option>
                ))}
              </Select>
            )}
          </Field>
        )}
        <span className="mono">
          {from} → <strong>{version}</strong>
        </span>
        <ul style={{ margin: 0, paddingLeft: 20 }}>
          <li>{t.k8sUpgradeWorkers}</li>
          <li>{t.k8sUpgradeFinal}</li>
          <li>{t.k8sUpgradeLocks}</li>
        </ul>
        {save.isError && <Alert tone="error">{errorText(save.error)}</Alert>}
      </div>
    </Modal>
  );
}

function WorkerCountDialog({ projectId, k, onClose }: { projectId: string; k: KubernetesCluster; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const refresh = useRefreshClusters(projectId);
  const [text, setText] = useState(String(k.workerCount));
  const count = workerCountOf(text);
  const save = useMutation({ mutationFn: (n: number) => api.setKubernetesWorkerCount(projectId, k.id, n), onSuccess: onClose, onSettled: refresh });
  const onlyFewer = k.workerCountChange === "fewer";
  const tooMany = onlyFewer && count !== undefined && count > k.workerCount;
  const valid = count !== undefined && count !== k.workerCount && !tooMany && k.workerCountChange !== "none";
  function submit(event: FormEvent) {
    event.preventDefault();
    if (valid && !save.isPending) {
      save.mutate(count);
    }
  }
  return (
    <Modal
      title={t.k8sCountTitle}
      onClose={() => !save.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={save.isPending}>
            {t.cancel}
          </Button>
          <Button type="submit" form="worker-count-form" variant="primary" disabled={!valid} loading={save.isPending}>
            {t.ctrChange}
          </Button>
        </>
      }
    >
      <form id="worker-count-form" onSubmit={submit} className="stack">
        <Field label={t.k8sWorkerCount} error={count === undefined ? t.k8sWorkerCountError : (tooMany || k.workerCountChange === "none") && (onlyFewer ? t.k8sCountFewer : t.k8sCountLocked)}>
          {(id) => <Input id={id} type="number" min={0} step={1} value={text} disabled={save.isPending} onChange={(event) => setText(event.target.value)} />}
        </Field>
        {count !== undefined && count < k.workerCount && <p style={{ margin: 0 }}>{fill(t.k8sFewer, { n: k.workerCount - count })}</p>}
        {save.isError && <Alert tone="error">{errorText(save.error)}</Alert>}
      </form>
    </Modal>
  );
}
