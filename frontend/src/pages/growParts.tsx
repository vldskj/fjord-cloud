import { useMutation } from "@tanstack/react-query";
import { useState } from "react";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { Alert, Button, Field, Input, Modal } from "../ui";

const GIB = 1024 ** 3;
const MAX_GIB = 1024;

// GrowDiskDialog asks for a disk's new size, larger than now. guest is the line on what the guest has to do.
export function GrowDiskDialog({
  name,
  sizeBytes,
  guest,
  grow,
  onDone,
  onClose,
}: {
  name: string;
  sizeBytes: number;
  guest: string;
  grow: (sizeGiB: number) => Promise<unknown>;
  onDone: () => void;
  onClose: () => void;
}) {
  const { t, errorText } = useI18n();
  const [size, setSize] = useState(() => String(Math.min(MAX_GIB, Math.ceil(sizeBytes / GIB) * 2)));
  const save = useMutation({
    mutationFn: () => grow(Number(size)),
    onSuccess: () => {
      onDone();
      onClose();
    },
    onError: onDone,
  });
  const n = Number(size);
  const valid = Number.isInteger(n) && n * GIB > sizeBytes && n <= MAX_GIB;
  const hint = fill(t.growMustBeLarger, { size: formatBytes(sizeBytes) });
  return (
    <Modal
      title={fill(t.growTitle, { name })}
      onClose={() => !save.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={save.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={!valid} loading={save.isPending} onClick={() => save.mutate()}>
            {t.growSubmit}
          </Button>
        </>
      }
    >
      <div className="stack">
        <Field label={t.growNewSize} hint={valid || size === "" ? hint : undefined} error={valid || size === "" ? undefined : hint}>
          {(id) => (
            <Input
              id={id}
              type="number"
              min={Math.floor(sizeBytes / GIB) + 1}
              max={MAX_GIB}
              value={size}
              disabled={save.isPending}
              onChange={(event) => setSize(event.target.value)}
            />
          )}
        </Field>
        <p className="muted small" style={{ margin: 0 }}>
          {guest} {t.growSpaceUnknown}
        </p>
        {save.isError && <Alert tone="error">{errorText(save.error)}</Alert>}
      </div>
    </Modal>
  );
}
