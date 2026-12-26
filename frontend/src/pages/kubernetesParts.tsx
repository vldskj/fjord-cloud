import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import type { KubernetesCluster, MachineType } from "../api";
import { keys } from "../app/queries";
import { fill } from "../format";
import { useI18n } from "../i18n";
import type { Messages } from "../i18n";
import { Alert, Badge, Button, Modal } from "../ui";
import type { Tone } from "../ui";
import { formatGB } from "./containerParts";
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

// isApiDown says that the cluster does not answer, so that how its workers were is not how they are.
export const isApiDown = (k: KubernetesCluster) => k.status === "Error" && k.runningVersion !== "" && k.runningVersion === k.version;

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

// isUpgrading holds also while an upgrade is stuck in status Error, as the API does not take a worker count then.
export const isUpgrading = (k: KubernetesCluster) =>
  k.runningVersion !== "" && (k.runningVersion !== k.version || k.workers.some((w) => w.status !== "Deleting" && w.version !== k.version));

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
  return `${size.cpu} vCPU · ${formatGB(size.memoryBytes)}`;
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

export function KubeconfigDialog({ projectId, cluster, onClose }: { projectId: string; cluster: KubernetesCluster; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const download = useMutation({
    mutationFn: () => api.kubeconfig(projectId, cluster.id),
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
  });
  return (
    <Modal
      title={t.k8sKubeconfig}
      onClose={() => !download.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={download.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" loading={download.isPending} onClick={() => download.mutate()}>
            {t.k8sDownload}
          </Button>
        </>
      }
    >
      <div className="stack">
        <p style={{ margin: 0 }}>{t.k8sKubeconfigWarning}</p>
        {download.isError && <Alert tone="error">{errorText(download.error)}</Alert>}
      </div>
    </Modal>
  );
}
