import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api } from "../api";
import type { KubernetesCluster, MachineType } from "../api";
import { keys } from "../app/queries";
import { fill, formatBytes, formatDate } from "../format";
import { useI18n } from "../i18n";
import type { Language, Messages } from "../i18n";
import { Alert, Badge, Button, DescriptionList, Modal } from "../ui";
import type { Tone } from "../ui";
import { BulkDeleteDialog } from "./listParts";
import type { DeleteFailure } from "./listParts";

export const clusterStatuses = ["Creating", "Running", "Upgrading", "Error", "Deleting"] as const;

export function clusterStatusText(t: Messages, status: string) {
  const texts: Record<string, string> = {
    Creating: t.k8sStatusCreating,
    Running: t.k8sStatusRunning,
    Upgrading: t.k8sStatusUpgrading,
    Error: t.k8sStatusError,
    Deleting: t.k8sStatusDeleting,
    Unknown: t.statusUnknown,
  };
  return texts[status] ?? status;
}

const clusterTones: Record<string, Tone> = { Creating: "info", Running: "success", Upgrading: "info", Error: "error", Deleting: "info" };

export function ClusterStatus({ status }: { status: string }) {
  const { t } = useI18n();
  return (
    <Badge tone={clusterTones[status] ?? "neutral"} dot>
      {clusterStatusText(t, status)}
    </Badge>
  );
}

// isApiDown says that the cluster does not answer, or that it is not known, so that how its workers were is not how they are.
export const isApiDown = (k: KubernetesCluster) =>
  k.status === "Unknown" || (k.status === "Error" && k.runningVersion !== "" && k.runningVersion === k.version);

const workerTones: Record<string, Tone> = { Creating: "info", Ready: "success", NotReady: "warning", Deleting: "info" };

export function WorkerStatus({ status, unknown }: { status: string; unknown: boolean }) {
  const { t } = useI18n();
  if (unknown && (status === "Ready" || status === "NotReady")) {
    return <Badge dot>{t.k8sWorkerUnknown}</Badge>;
  }
  const texts: Record<string, string> = {
    Creating: t.k8sWorkerCreating,
    Ready: t.k8sWorkerReady,
    NotReady: t.k8sWorkerNotReady,
    Deleting: t.k8sWorkerDeleting,
  };
  return (
    <Badge tone={workerTones[status] ?? "neutral"} dot>
      {texts[status] ?? status}
    </Badge>
  );
}

export function certificatesText(t: Messages, language: Language, { renewBy }: { renewBy: string | null }): string {
  if (!renewBy) {
    return t.k8sCertificatesUnknown;
  }
  return fill(Date.parse(renewBy) < Date.now() ? t.k8sCertificatesOver : t.k8sCertificates, { date: formatDate(renewBy, language) });
}

export const waitsForRoom = (k: KubernetesCluster) => k.workers.some((w) => w.reason === "NO_CAPACITY");

// clusterFailure explains the status Error. The API's own message is about parts users do not know of.
export function clusterFailure(t: Messages, k: KubernetesCluster): { title: string; body?: string } | undefined {
  if (k.status !== "Error") {
    return undefined;
  }
  if (k.runningVersion === "") {
    return { title: t.k8sCreateFailed, body: t.k8sRetried };
  }
  return k.runningVersion !== k.version ? { title: t.k8sUpgradeFailed, body: t.k8sRetried } : { title: t.k8sApiDown };
}

export function workersText(t: Messages, k: KubernetesCluster) {
  if (isApiDown(k)) {
    return fill(t.k8sWorkersValue, { n: k.workerCount });
  }
  // An upgrade has one more for a while.
  const ready = Math.min(k.workers.filter((w) => w.status === "Ready").length, k.workerCount);
  return ready === k.workerCount ? fill(t.k8sWorkersValue, { n: ready }) : fill(t.k8sWorkersReady, { n: k.workerCount, m: ready });
}

export function workerSizeText(size: { cpu: number; memoryBytes: number }) {
  return `${size.cpu} vCPU · ${formatBytes(size.memoryBytes)}`;
}

// What the API takes for workers.
export const fitsWorker = (type: MachineType) => type.cpu >= 2 && type.memoryBytes >= 2 * 1024 ** 3 && type.rootDiskBytes >= 20 * 1024 ** 3;

export function workerCountOf(text: string) {
  const n = Number(text);
  return text.trim() !== "" && Number.isInteger(n) && n >= 0 && n <= 255 ? n : undefined;
}

// upgradesOf lists the versions a cluster can go to: newer ones, at most one minor version up.
export function upgradesOf(version: string, offered: string[]) {
  const parse = (v: string) => /^v1\.(\d+)\.(\d+)$/.exec(v)?.slice(1).map(Number);
  const from = parse(version);
  return offered.filter((v) => {
    const to = parse(v);
    return from && to && (to[0] === from[0] ? to[1] > from[1] : to[0] === from[0] + 1);
  });
}

export function useRefreshClusters(projectId: string) {
  const queryClient = useQueryClient();
  return () => void queryClient.invalidateQueries({ queryKey: keys.kubernetesClusters(projectId) });
}

export function DeleteClustersDialog({
  projectId,
  clusters,
  onDone,
  onClose,
}: {
  projectId: string;
  clusters: KubernetesCluster[];
  onDone: (failures: DeleteFailure[]) => void;
  onClose: () => void;
}) {
  const { t } = useI18n();
  return (
    <BulkDeleteDialog
      noun={t.nounCluster}
      message={t.k8sDeleteMessage}
      picks={clusters.map((k) => ({ id: k.id, name: k.name, detail: fill(t.k8sDeleteWorkers, { n: k.workerCount }) }))}
      remove={(pick) => api.deleteKubernetesCluster(projectId, pick.id)}
      onDone={onDone}
      onClose={onClose}
    />
  );
}

// The API gives a kubeconfig for this long; see domain/kubernetes_access.go.
const KUBECONFIG_DAYS = 90;
const DAY_MS = 24 * 60 * 60 * 1000;

// KubeconfigDialog gets the user's own kubeconfig. With renew it ends the earlier ones.
export function KubeconfigDialog({ projectId, cluster, renew, onClose }: { projectId: string; cluster: KubernetesCluster; renew: boolean; onClose: () => void }) {
  const { t, language, errorText } = useI18n();
  const refresh = useRefreshClusters(projectId);
  const [until] = useState(() => new Date(Date.now() + KUBECONFIG_DAYS * DAY_MS).toISOString());
  const download = useMutation({
    mutationFn: () => api.kubeconfig(projectId, cluster.id, renew),
    gcTime: 0, // it holds a secret
    onSuccess: (file) => {
      const url = URL.createObjectURL(file);
      const link = document.createElement("a");
      link.href = url;
      link.download = `${cluster.name}.yaml`;
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 1000); // some browsers read it after the click
      onClose();
    },
    onSettled: refresh,
  });
  return (
    <Modal
      title={renew ? t.k8sRenewTitle : t.k8sKubeconfig}
      onClose={() => !download.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={download.isPending}>
            {t.cancel}
          </Button>
          <Button variant={renew ? "danger" : "primary"} loading={download.isPending} onClick={() => download.mutate()}>
            {renew ? t.k8sRenew : t.k8sDownload}
          </Button>
        </>
      }
    >
      <div className="stack">
        {renew ? <Alert tone="warning">{t.k8sRenewWarning}</Alert> : <p style={{ margin: 0 }}>{t.k8sKubeconfigWarning}</p>}
        <DescriptionList items={[{ label: t.k8sExpires, value: formatDate(until, language) }]} />
        {download.isError && <Alert tone="error">{errorText(download.error)}</Alert>}
      </div>
    </Modal>
  );
}

// MyKubeconfig says until when the user's kubeconfig works.
export function MyKubeconfig({ cluster, onRenew }: { cluster: KubernetesCluster; onRenew: () => void }) {
  const { t, language } = useI18n();
  if (!cluster.access) {
    return <>—</>;
  }
  const mine = cluster.access.mine;
  if (!mine) {
    return <>{t.k8sMineNone}</>;
  }
  const left = Date.parse(mine.expiresAt) - Date.now();
  return (
    <span className="row">
      <span>{fill(t.k8sMineUntil, { date: formatDate(mine.expiresAt, language) })}</span>
      {left <= 0 ? <Badge tone="error">{t.k8sMineExpired}</Badge> : left <= 14 * DAY_MS && <Badge tone="warning">{t.k8sMineSoon}</Badge>}
      {left > 0 && (
        <Button size="sm" disabled={cluster.status === "Deleting" || cluster.runningVersion === ""} onClick={onRenew}>
          {t.k8sRenew}
        </Button>
      )}
    </span>
  );
}

// StuckAccess warns of kubeconfigs that should have ended, and of accounts that were not a member's. It names the cluster where the screen is not about one.
export function StuckAccess({ clusters, named = false }: { clusters: KubernetesCluster[]; named?: boolean }) {
  const { t } = useI18n();
  const stuck = clusters.flatMap((k) => (k.access?.stuck ?? []).map((item) => ({ ...item, cluster: k.name })));
  const unchecked = clusters.filter((k) => k.access?.unchecked);
  const reasons = { UNREACHABLE: t.k8sStuckUnreachable, RESTORED: t.k8sStuckRestored, PENDING: t.k8sStuckPending };
  const removed = clusters.filter((k) => (k.access?.removed ?? []).length > 0);
  const warning = (stuck.length > 0 || unchecked.length > 0) && (
    <Alert tone="warning" title={stuck.length > 0 ? t.k8sStuck : t.k8sUnchecked}>
      {stuck.map((item) => {
        const whose = item.userId === "" ? t.k8sStuckCertificate : fill(t.k8sStuckOf, { name: item.displayName || item.userId });
        const why = item.reason === "REFUSED" ? fill(t.k8sStuckRefused, { policy: item.by }) : reasons[item.reason];
        return (
          <div key={`${item.cluster}/${item.userId}`}>
            {named && `${item.cluster}: `}
            {whose} {why}
          </div>
        );
      })}
      {(stuck.length > 0 || named) &&
        unchecked.map((k) => (
          <div key={k.id}>
            {named && `${k.name}: `}
            {t.k8sUncheckedOf}
          </div>
        ))}
    </Alert>
  );
  return (
    <>
      {warning}
      {removed.length > 0 && (
        <Alert tone="warning" title={t.k8sRemoved}>
          {removed.map((k) => (
            <div key={k.id}>
              {named && `${k.name}: `}
              <span className="mono">{k.access?.removed.join(", ")}</span>
            </div>
          ))}
        </Alert>
      )}
    </>
  );
}

// RevokeAllDialog ends every kubeconfig of a cluster. Only admins get to it.
export function RevokeAllDialog({ projectId, cluster, onClose }: { projectId: string; cluster: KubernetesCluster; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const refresh = useRefreshClusters(projectId);
  const revoke = useMutation({
    mutationFn: () => api.revokeKubeconfigs(projectId, cluster.id),
    onSuccess: onClose,
    onSettled: refresh,
  });
  return (
    <Modal
      title={t.k8sRevokeAll}
      onClose={() => !revoke.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={revoke.isPending}>
            {t.cancel}
          </Button>
          <Button variant="danger" loading={revoke.isPending} onClick={() => revoke.mutate()}>
            {t.k8sRevoke}
          </Button>
        </>
      }
    >
      <div className="stack">
        <Alert tone="warning">{t.k8sRevokeAllWarning}</Alert>
        {revoke.isError && <Alert tone="error">{errorText(revoke.error)}</Alert>}
      </div>
    </Modal>
  );
}
