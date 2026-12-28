import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Maximize2, Plus } from "lucide-react";
import { useState } from "react";
import { api } from "../api";
import { Link } from "react-router";
import type { MediaDrive, VirtualMachine, Volume } from "../api";
import { projectPath } from "../app/Layout";
import { keys, useDiskGrowthOn, useVolumes } from "../app/queries";
import { useTellElsewhere } from "../app/leaving";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { AttachVolumeDialog, DetachDialog, MAX_VOLUMES_PER_VM, MountGuide, VolumeStatus } from "./volumeParts";
import { Alert, Badge, Button, Card, Spinner, TableWrap, useConfirm } from "../ui";
import { MediaRow } from "./mediaParts";
import { GrowDiskDialog } from "./growParts";

export { isMediaBusy } from "./mediaParts";

// A CD-ROM of a VM installed from an ISO: 0 holds the install ISO, 1 the driver ISO.
export type Cdrom = { index: 0 | 1; name: string; sizeBytes?: number };

// VolumesTab lists a VM's root disk and attached volumes, with where each shows up in the guest.
// rootImport is the root disk's image import progress while it is not done yet. rootGrowing says the cluster has not
// given the root disk the VM's size yet; rootBusy is why the VM's disk cannot change now, volumesBlocked why no volume can
// be attached or detached, and driveBlocked why no ISO can be put in or taken out.
export function VolumesTab({
  projectId,
  vm,
  rootSize,
  rootGrowing,
  rootGrowMessage,
  rootBusy,
  volumesBlocked,
  driveBlocked,
  onRootGrown,
  imageName,
  rootImport,
  fromIso,
  cdroms,
  media,
  stopped,
}: {
  projectId: string;
  vm: VirtualMachine;
  rootSize: string;
  rootGrowing: boolean;
  rootGrowMessage?: string;
  rootBusy?: string;
  volumesBlocked?: string;
  driveBlocked?: string;
  onRootGrown: () => void;
  imageName: string;
  rootImport: string;
  fromIso: boolean;
  cdroms: Cdrom[];
  media?: MediaDrive;
  stopped: boolean;
}) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const confirm = useConfirm();
  const { orTell } = useTellElsewhere();
  const eject = useMutation({
    mutationFn: ({ index, createdAt }: { index: 0 | 1; createdAt: string }) =>
      orTell({ noun: "CD-ROM", verb: t.volEject, name: vm.name }, api.ejectCdrom(projectId, vm.id, index, createdAt)),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) });
      void queryClient.invalidateQueries({ queryKey: keys.vms(projectId) });
    },
  });
  async function askEject(cd: Cdrom) {
    const ok = await confirm({
      title: fill(t.volEjectTitle, { name: cd.name }),
      message: fill(t.volEjectConfirm, { name: cd.name, vm: vm.name }),
      confirmLabel: t.volEject,
      cancelLabel: t.cancel,
    });
    if (ok) {
      eject.mutate({ index: cd.index, createdAt: vm.createdAt });
    }
  }
  const volumes = useVolumes(projectId);
  const [attaching, setAttaching] = useState(false);
  const [growing, setGrowing] = useState(false);
  const growthOn = useDiskGrowthOn();
  const growBlocked = !growthOn ? t.growOff : rootGrowing ? t.growBusy : rootImport ? t.growRootNotMade : rootBusy;
  const [detaching, setDetaching] = useState<Volume | undefined>();
  const attached = (volumes.data ?? []).filter((v) => v.vmId === vm.id);
  const full = attached.length >= MAX_VOLUMES_PER_VM;

  return (
    <div className="stack">
      <Card
        title={
          <span className="row">
            {t.volDisks} <span className="muted">({volumes.data ? attached.length + 2 + cdroms.length : "—"})</span>
          </span>
        }
        description={t.volDisksHint}
        actions={
          <Button variant="primary" icon={Plus} disabled={Boolean(volumesBlocked) || full || !volumes.isSuccess} title={volumesBlocked ?? (full ? t.volLimitReached : undefined)} onClick={() => setAttaching(true)}>
            {t.volAttachVolume}
          </Button>
        }
        flush
      >
        {volumesBlocked && (
          <p className="muted small" style={{ margin: 0, padding: "8px 16px", textAlign: "right" }}>
            {volumesBlocked}
          </p>
        )}
        {eject.isError && (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(eject.error)}</Alert>
          </div>
        )}
        {rootGrowing && rootGrowMessage && (
          <div style={{ padding: 16 }}>
            <Alert tone="warning" title={t.growFailedTitle}>
              {rootGrowMessage}
            </Alert>
          </div>
        )}
        {volumes.isError && (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(volumes.error)}</Alert>
          </div>
        )}
        <TableWrap>
          <table className="table">
            <thead>
              <tr>
                <th>{t.name}</th>
                <th>{t.status}</th>
                <th className="num">{t.volSize}</th>
                <th>{t.volDevicePath}</th>
                <th>
                  <span className="sr-only">{t.actions}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td>
                  <strong>{t.volRootDisk}</strong>{" "}
                  <span className="cell-sub">{fromIso ? fill(t.vmIsoInstall, { name: imageName }) : fill(t.volRootImage, { name: imageName })}</span>
                </td>
                <td>
                  {rootImport ? (
                    <Badge tone="info" dot>
                      {t.detailDiskImport} · {rootImport}
                    </Badge>
                  ) : rootGrowing ? (
                    <Badge tone="info" dot>
                      {t.growing}
                    </Badge>
                  ) : (
                    <Badge>{t.volStatusInUse}</Badge>
                  )}
                </td>
                <td className="num">{rootGrowing && rootSize !== formatBytes(vm.rootDiskBytes) ? `${rootSize} → ${formatBytes(vm.rootDiskBytes)}` : rootSize}</td>
                <td className="mono small">/dev/vda</td>
                <td className="num">
                  <Button size="sm" variant="ghost" icon={Maximize2} disabled={Boolean(growBlocked)} title={growBlocked} onClick={() => setGrowing(true)}>
                    {t.growAction}
                  </Button>
                </td>
              </tr>
              {cdroms.map((cd) => (
                <tr key={`cdrom-${cd.index}`}>
                  <td>
                    <strong>{cd.name}</strong> <span className="cell-sub">{t.volCdrom}</span>
                  </td>
                  <td>
                    <Badge>{t.volCdromAttached}</Badge>
                  </td>
                  <td className="num">{cd.sizeBytes ? formatBytes(cd.sizeBytes) : ""}</td>
                  <td className="mono small">SATA</td>
                  <td className="num">
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={Boolean(driveBlocked) || !stopped || eject.isPending}
                      title={driveBlocked ?? (stopped ? undefined : t.makeImageStopFirst)}
                      onClick={() => void askEject(cd)}
                    >
                      {t.volEject}
                    </Button>
                  </td>
                </tr>
              ))}
              <MediaRow projectId={projectId} vm={vm} media={media} stopped={stopped} blocked={driveBlocked} />
              {attached.map((v) => (
                <tr key={v.id}>
                  <td>
                    <Link to={projectPath(projectId, `volumes/${v.id}`)}>{v.name}</Link>
                  </td>
                  <td>
                    <VolumeStatus volume={v} />
                  </td>
                  <td className="num">{formatBytes(v.sizeBytes)}</td>
                  <td className="mono small" style={{ overflowWrap: "anywhere" }}>
                    {v.devicePath}
                  </td>
                  <td className="num">
                    <Button size="sm" variant="ghost" disabled={Boolean(volumesBlocked)} title={volumesBlocked} onClick={() => setDetaching(v)}>
                      {t.volDetach}
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </TableWrap>
        {volumes.isLoading && (
          <div style={{ padding: 16 }}>
            <Spinner label={t.loading} />
          </div>
        )}
      </Card>

      <MountGuide volumes={attached.filter((v) => v.status === "InUse")} />

      {attaching && <AttachVolumeDialog projectId={projectId} vm={vm} volumes={volumes.data ?? []} onClose={() => setAttaching(false)} />}
      {detaching && <DetachDialog projectId={projectId} volume={detaching} vmName={vm.name} onClose={() => setDetaching(undefined)} />}
      {growing && (
        <GrowDiskDialog
          name={`${vm.name} ${t.volRootDisk}`}
          sizeBytes={vm.rootDiskBytes}
          guest={t.growRootGuest}
          grow={(sizeGiB) => api.growRootDisk(projectId, vm.id, vm.createdAt, sizeGiB)}
          onDone={onRootGrown}
          onClose={() => setGrowing(false)}
        />
      )}
    </div>
  );
}
