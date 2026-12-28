import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api } from "../api";
import type { Image, MediaDrive, VirtualMachine } from "../api";
import { keys, useImages } from "../app/queries";
import { useTellElsewhere } from "../app/leaving";
import { formatBytes } from "../format";
import { useI18n } from "../i18n";
import { Alert, Badge, Button, Modal } from "../ui";
import { QuotaNote, quotaExcess, useProjectUsage } from "./quotaParts";

const GiB = 1024 ** 3;

// isoCopyBytes is what a copy of an ISO takes: its cache, whole GiB that hold it, or 1 GiB when its size is not known.
export function isoCopyBytes(image?: Image) {
  return image?.minRootDiskBytes ? Math.ceil(image.minRootDiskBytes / GiB) * GiB : GiB;
}

// isMediaBusy says the drive is changing, so the VM is read more often.
export function isMediaBusy(media?: MediaDrive) {
  return media?.status === "Inserting" || media?.status === "Ejecting";
}

// MediaRow is the VM's own CD-ROM drive in its disks table: what is in it, and putting an ISO in, swapping it and taking
// it out, also while the VM runs. A VM made before the drive gets it with its first ISO, put in while it is stopped.
// blocked is why the drive cannot change now.
export function MediaRow({
  projectId,
  vm,
  media,
  stopped,
  blocked,
}: {
  projectId: string;
  vm: VirtualMachine;
  media?: MediaDrive;
  stopped: boolean;
  blocked?: string;
}) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const { orTell } = useTellElsewhere();
  const images = useImages(projectId);
  const [picking, setPicking] = useState(false);
  const eject = useMutation({
    mutationFn: (createdAt: string) => orTell({ noun: "CD-ROM", verb: t.volEject, name: vm.name }, api.ejectMedia(projectId, vm.id, createdAt)),
    onSettled: () => void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) }),
  });
  const iso = images.data?.find((image) => image.id === media?.imageId);
  const status = media ? (!media.drive ? "NoDrive" : media.imageId ? media.status : media.status === "Ejecting" ? "Ejecting" : "Empty") : "Unknown";
  const badge = {
    Unknown: <Badge>{t.statusUnknown}</Badge>,
    NoDrive: <Badge>{t.mediaNoDrive}</Badge>,
    Empty: <Badge>{t.mediaEmpty}</Badge>,
    Inserting: (
      <Badge tone="info" dot>
        {t.mediaInserting}
      </Badge>
    ),
    Inserted: <Badge tone="success">{t.mediaInserted}</Badge>,
    Ejecting: (
      <Badge tone="info" dot>
        {t.mediaEjecting}
      </Badge>
    ),
    Failed: <Badge tone="error">{t.mediaFailed}</Badge>,
  }[status];
  const held = media?.imageId !== undefined && media.imageId !== "";
  const insertBlocked = blocked ?? (media !== undefined && !media.drive && !stopped ? t.mediaStopFirst : undefined);
  return (
    <>
      <tr>
        <td>
          <strong>{t.volCdrom}</strong> {held && <span className="cell-sub">{iso?.name ?? media?.imageId}</span>}
        </td>
        <td>
          {badge}
          {status === "Failed" && <div className="cell-sub">{t.mediaFailedText}</div>}
          {eject.isError && <div className="cell-sub">{errorText(eject.error)}</div>}
        </td>
        <td className="num">{held ? formatBytes(isoCopyBytes(iso)) : "—"}</td>
        <td className="mono small">SATA</td>
        <td className="num">
          {media && (
            <span className="row" style={{ justifyContent: "flex-end" }}>
              {(status === "Inserted" || status === "Inserting") && (
                <Button size="sm" variant="ghost" disabled={Boolean(blocked)} title={blocked} onClick={() => setPicking(true)}>
                  {t.mediaSwap}
                </Button>
              )}
              {(status === "Empty" || status === "Ejecting" || status === "NoDrive") && (
                <Button size="sm" variant="ghost" disabled={Boolean(insertBlocked)} title={insertBlocked} onClick={() => setPicking(true)}>
                  {t.mediaInsert}
                </Button>
              )}
              {held && (
                <Button size="sm" variant="ghost" disabled={Boolean(blocked) || eject.isPending} title={blocked} onClick={() => eject.mutate(vm.createdAt)}>
                  {t.volEject}
                </Button>
              )}
            </span>
          )}
        </td>
      </tr>
      {picking && <InsertMediaDialog projectId={projectId} vm={vm} current={held ? iso : undefined} swap={held} onClose={() => setPicking(false)} />}
    </>
  );
}

// InsertMediaDialog picks a ready ISO, the project's or a public one, to put in the drive or swap for the one in it.
function InsertMediaDialog({
  projectId,
  vm,
  current,
  swap,
  onClose,
}: {
  projectId: string;
  vm: VirtualMachine;
  current?: Image;
  swap: boolean;
  onClose: () => void;
}) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const { orTell } = useTellElsewhere();
  const images = useImages(projectId);
  const usage = useProjectUsage(projectId);
  const isos = (images.data ?? []).filter((image) => image.format === "iso");
  const [picked, setPicked] = useState("");
  const chosen = isos.find((image) => image.id === picked);
  const insert = useMutation({
    mutationFn: (imageId: string) =>
      orTell({ noun: "CD-ROM", verb: swap ? t.mediaSwap : t.mediaInsertButton, name: vm.name }, api.insertMedia(projectId, vm.id, imageId, vm.createdAt)),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: keys.vm(projectId, vm.id) });
      void queryClient.invalidateQueries({ queryKey: keys.projectUsage(projectId) });
      onClose();
    },
  });
  const more = chosen ? isoCopyBytes(chosen) - (current ? isoCopyBytes(current) : 0) : 0;
  const exceeded = usage.data && chosen && more > 0 ? quotaExcess(usage.data.usage, usage.data.quota, { diskBytes: more }) : [];
  return (
    <Modal
      title={swap ? t.mediaSwapTitle : t.mediaInsert}
      onClose={() => !insert.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" disabled={insert.isPending} onClick={onClose}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={!chosen} loading={insert.isPending} onClick={() => insert.mutate(picked)}>
            {swap ? t.mediaSwap : t.mediaInsertButton}
          </Button>
        </>
      }
    >
      <fieldset className="stack" disabled={insert.isPending} style={{ border: 0, padding: 0, margin: 0 }}>
        <legend className="field-label">{t.mediaIsoLabel}</legend>
        {images.isError && <Alert tone="error">{errorText(images.error)}</Alert>}
        {images.isSuccess && isos.length === 0 && <span className="muted">{t.mediaNoIsos}</span>}
        {isos.map((image) => {
          const ready = image.status === "Ready";
          return (
            <label key={image.id} className="row" style={{ alignItems: "flex-start" }}>
              <input type="radio" name="media-iso" value={image.id} disabled={!ready} checked={picked === image.id} onChange={() => setPicked(image.id)} />
              <span>
                {image.name}
                <span className="cell-sub">
                  {ready
                    ? `${formatBytes(isoCopyBytes(image))} · ${image.scope === "public" ? t.mediaScopePublic : t.mediaScopeProject}`
                    : t.mediaPreparing}
                </span>
              </span>
            </label>
          );
        })}
        <QuotaNote exceeded={exceeded} />
        {insert.isError && <Alert tone="error">{errorText(insert.error)}</Alert>}
      </fieldset>
    </Modal>
  );
}
