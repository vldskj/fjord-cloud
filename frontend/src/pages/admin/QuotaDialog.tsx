import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api } from "../../api";
import type { ProjectAmounts, ProjectSummary } from "../../api";
import { keys } from "../../app/queries";
import { fill } from "../../format";
import { quotaText, useI18n } from "../../i18n";
import { Alert, Button, Field, Input, Modal } from "../../ui";

// How many of the stored unit are one of what is typed: limits are kept in thousandths of a vCPU and in bytes.
const scale = { cpu: 1000, bytes: 1024 ** 3, count: 1 };

// QuotaDialog sets all limits of a project. An empty field is no limit.
export function QuotaDialog({ project, usage, quota, onClose }: { project: ProjectSummary; usage: ProjectAmounts; quota: ProjectAmounts; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const resources = quotaText.resources(t);
  const [opened] = useState(quota); // what the fields were filled from, also when the project is loaded again meanwhile
  const [initial] = useState(() =>
    Object.fromEntries(resources.map(({ resource, unit }) => [resource, quota[resource] === undefined ? "" : String(quota[resource]! / scale[unit])])),
  );
  const [typed, setTyped] = useState(initial);
  const parse = ({ resource, unit }: (typeof resources)[number]) => {
    const text = typed[resource].trim();
    if (text === "") {
      return undefined;
    }
    if (text === initial[resource]) {
      return opened[resource];
    }
    if (!(unit === "count" ? /^\d+$/ : /^\d+(\.\d+)?$/).test(text)) {
      return NaN;
    }
    const value = Math.round(Number(text) * scale[unit]);
    // Something very small must not become 0, which would forbid all of it.
    return value === 0 && Number(text) > 0 ? NaN : value;
  };
  const values = resources.map((r) => ({ ...r, value: parse(r) }));
  const valid = values.every(({ value }) => value === undefined || value <= Number.MAX_SAFE_INTEGER);
  const save = useMutation({
    mutationFn: () =>
      api.admin.updateProject(project.id, { quota: Object.fromEntries(values.filter(({ value }) => value !== undefined).map(({ resource, value }) => [resource, value])) }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: keys.adminProjects });
      void queryClient.invalidateQueries({ queryKey: keys.projectUsage(project.id) });
      onClose();
    },
  });

  return (
    <Modal
      title={t.quotaEdit}
      onClose={() => !save.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={save.isPending}>
            {t.cancel}
          </Button>
          <Button type="submit" form="quota-form" variant="primary" disabled={!valid} loading={save.isPending}>
            {t.save}
          </Button>
        </>
      }
    >
      <form
        id="quota-form"
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          if (valid && !save.isPending) {
            save.mutate();
          }
        }}
      >
        <fieldset className="stack plain-fieldset" disabled={save.isPending}>
          <p style={{ margin: 0 }}>{t.quotaIntro}</p>
          <div className="quota-fields">
            {values.map(({ resource, unit, label, note, value }) => (
              <Field
                key={resource}
                label={unit === "bytes" ? `${label} (GiB)` : label}
                hint={[fill(t.quotaNow, { n: quotaText.amount(resource, usage[resource] ?? 0) }), note].filter(Boolean).join(". ")}
                error={
                  Number.isNaN(value)
                    ? unit === "count"
                      ? t.quotaBadCount
                      : t.quotaBadAmount
                    : value !== undefined && value > Number.MAX_SAFE_INTEGER
                      ? t.quotaTooLarge
                      : undefined
                }
              >
                {(field) => (
                  <Input
                    id={field}
                    inputMode={unit === "count" ? "numeric" : "decimal"}
                    autoComplete="off"
                    placeholder={t.dashQuotaUnset}
                    value={typed[resource]}
                    onChange={(event) => setTyped({ ...typed, [resource]: event.target.value })}
                  />
                )}
              </Field>
            ))}
          </div>
          {save.isError && <Alert tone="error">{errorText(save.error)}</Alert>}
        </fieldset>
      </form>
    </Modal>
  );
}
