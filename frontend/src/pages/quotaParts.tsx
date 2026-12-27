import { useQuery } from "@tanstack/react-query";
import { api, ApiError } from "../api";
import type { ProjectAmounts, ProjectUsage, QuotaExcess } from "../api";
import { keys, LIST_REFRESH_MS, untilLost } from "../app/queries";
import { quotaText, useI18n } from "../i18n";
import type { Messages } from "../i18n";
import { Alert, Badge } from "../ui";

// useProjectUsage loads what a project has and may have. For an API of the version before, which knows no limits, that
// is null and not an error.
export function useProjectUsage(projectId: string) {
  return useQuery({
    queryKey: keys.projectUsage(projectId),
    queryFn: ({ signal }) =>
      api.projectUsage(projectId, signal).then(
        (usage) => (usage.quota ? usage : null),
        (error: unknown) => {
          if (error instanceof ApiError && error.status === 404) {
            return null;
          }
          throw error;
        },
      ),
    refetchInterval: untilLost<ProjectUsage | null>(LIST_REFRESH_MS),
    enabled: projectId !== "",
  });
}

// quotaExcess says which limits go over when a project gets more, as the API will.
export function quotaExcess(usage: ProjectAmounts, quota: ProjectAmounts, more: ProjectAmounts): QuotaExcess[] {
  return (Object.keys(more) as Array<keyof ProjectAmounts>).flatMap((resource) => {
    const [requested, used, limit] = [more[resource] ?? 0, usage[resource] ?? 0, quota[resource]];
    return limit !== undefined && requested > 0 && used + requested > limit ? [{ resource, requested, used, limit }] : [];
  });
}

export function limited(t: Messages, quota: ProjectAmounts) {
  return quotaText.resources(t).filter(({ resource }) => quota[resource] !== undefined);
}

// QuotaList shows what is used of each limit of a project, or that there is none.
export function QuotaList({ usage, quota }: { usage: ProjectAmounts; quota: ProjectAmounts }) {
  const { t } = useI18n();
  const rows = limited(t, quota);
  if (rows.length === 0) {
    return null;
  }
  return (
    <dl className="usage-grid">
      {rows.map(({ resource, label }) => (
        <div className="cell-main" key={resource}>
          <dt className="cell-sub">{label}</dt>
          <dd>
            <Limited resource={resource} usage={usage} quota={quota} />
          </dd>
        </div>
      ))}
    </dl>
  );
}

// Limited is one amount with its limit, as in "10.5 / 16".
export function Limited({ resource, usage, quota }: { resource: keyof ProjectAmounts; usage: ProjectAmounts; quota: ProjectAmounts }) {
  const { t } = useI18n();
  const [used, limit] = [usage[resource], quota[resource]];
  const over = limit !== undefined && (used ?? 0) > limit;
  return (
    <span className="usage-value">
      {used === undefined ? "—" : quotaText.amount(resource, used)}
      {limit !== undefined && (
        <>
          {" "}
          <span className="usage-limit">/ {quotaText.amount(resource, limit)}</span> {over && <Badge tone="error">{t.quotaOver}</Badge>}
        </>
      )}
    </span>
  );
}

// QuotaNote says before a request that it will be refused, and why.
export function QuotaNote({ exceeded }: { exceeded: QuotaExcess[] }) {
  const { t } = useI18n();
  return exceeded.length > 0 ? <Alert tone="warning">{quotaText.exceeded(t, exceeded)}</Alert> : null;
}
