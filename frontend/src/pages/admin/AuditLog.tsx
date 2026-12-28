import { keepPreviousData, useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { Search } from "lucide-react";
import { useEffect, useState } from "react";
import { api } from "../../api";
import type { AuditEntry } from "../../api";
import { auditAction } from "../../auditActions";
import { keys, untilRead } from "../../app/queries";
import { fill, formatDateTime } from "../../format";
import { quotaText, useI18n } from "../../i18n";
import type { Messages } from "../../i18n";
import { Alert, Badge, Breadcrumbs, Button, DescriptionList, Empty, Input, ListCard, Modal, Select, Spinner, TableWrap } from "../../ui";

const DAY = 24 * 60 * 60 * 1000;
const tones = { ok: "success", refused: "warning", failed: "error", cancelled: "neutral", unknown: "neutral" } as const;

export function AuditLog() {
  const { t, language, errorText } = useI18n();
  const [search, setSearch] = useState("");
  const [q, setQ] = useState("");
  const [projectId, setProjectId] = useState("");
  const [result, setResult] = useState("");
  const [days, setDays] = useState(7); // 0 is all
  const [shown, setShown] = useState<AuditEntry>();
  useEffect(() => {
    const timer = window.setTimeout(() => setQ(search.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [search]);

  const projects = useQuery({ queryKey: keys.adminProjects, queryFn: ({ signal }) => api.admin.projects(signal), refetchInterval: untilRead });
  const log = useInfiniteQuery({
    queryKey: keys.adminAudit({ q, projectId, result, days }),
    queryFn: ({ pageParam, signal }) =>
      api.admin.audit({ q, projectId, result, before: pageParam, since: days ? new Date(Date.now() - days * DAY).toISOString() : undefined }, signal),
    initialPageParam: 0,
    getNextPageParam: (page) => (page.more ? page.entries[page.entries.length - 1].id : undefined),
    placeholderData: keepPreviousData,
    refetchInterval: untilRead,
  });
  const entries = log.data?.pages.flatMap((page) => page.entries) ?? [];
  const results = resultNames(t);

  return (
    <>
      <Breadcrumbs crumbs={[{ label: t.navAccounts }, { label: t.navAudit }]} />
      <ListCard
        title={t.navAudit}
        filters={
          <>
            <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
              <Search size={16} className="muted" aria-hidden />
              <Input type="search" aria-label={t.audSearch} placeholder={t.audSearch} maxLength={200} value={search} onChange={(event) => setSearch(event.target.value)} />
            </div>
            <div className="toolbar-filter">
              <Select aria-label={t.project} value={projectId} onChange={(event) => setProjectId(event.target.value)}>
                <option value="">{t.audAllProjects}</option>
                {(projects.data ?? []).map((project) => (
                  <option key={project.id} value={project.id}>
                    {project.name}
                  </option>
                ))}
              </Select>
            </div>
            <div className="toolbar-filter">
              <Select aria-label={t.audResult} value={result} onChange={(event) => setResult(event.target.value)}>
                <option value="">{t.audAllResults}</option>
                <option value="ok">{results.ok}</option>
                <option value="refused">{results.refused}</option>
                <option value="failed">{results.failed}</option>
                <option value="cancelled">{results.cancelled}</option>
              </Select>
            </div>
            <div className="toolbar-filter">
              <Select aria-label={t.audPeriod} value={days} onChange={(event) => setDays(Number(event.target.value))}>
                <option value={1}>{t.aud1d}</option>
                <option value={7}>{t.aud7d}</option>
                <option value={30}>{t.aud30d}</option>
                <option value={0}>{t.audAnyTime}</option>
              </Select>
            </div>
          </>
        }
        footer={
          log.hasNextPage && (
            <div style={{ textAlign: "center" }}>
              <Button loading={log.isFetchingNextPage} onClick={() => void log.fetchNextPage()}>
                {t.audOlder}
              </Button>
            </div>
          )
        }
      >
        {log.isError && (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(log.error)}</Alert>
          </div>
        )}
        {log.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : entries.length === 0 ? (
          !log.isError && <Empty title={t.audEmpty} />
        ) : (
          <TableWrap aria-busy={log.isPlaceholderData}>
            <table className="table">
              <thead>
                <tr>
                  <th>{t.audTime}</th>
                  <th>{t.kindUser}</th>
                  <th>{t.audAction}</th>
                  <th>{t.audTarget}</th>
                  <th>{t.project}</th>
                  <th>{t.audResult}</th>
                </tr>
              </thead>
              <tbody>
                {entries.map((entry) => (
                  <tr key={entry.id}>
                    <td className="muted" style={{ whiteSpace: "nowrap" }}>
                      {formatDateTime(entry.at, language, true)}
                    </td>
                    <td>{userOf(entry, t)}</td>
                    <td>
                      <div className="cell-main">
                        <button type="button" className="text-btn" onClick={() => setShown(entry)}>
                          {auditAction(entry.action, language)}
                        </button>
                        {entry.detail && <span className="cell-sub">{changeOf(entry.detail, t)}</span>}
                      </div>
                    </td>
                    <td style={{ overflowWrap: "anywhere" }}>
                      <Target entry={entry} />
                    </td>
                    <td>{entry.projectName || entry.projectId || "—"}</td>
                    <td>
                      <div className="cell-main">
                        <span>
                          <Badge dot tone={tones[entry.result]}>
                            {results[entry.result]}
                          </Badge>
                        </span>
                        <span className="cell-sub">
                          {[reasonOf(entry, t), entry.count > 1 && fill(t.audTimes, { count: entry.count })].filter(Boolean).join(" · ")}
                        </span>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </TableWrap>
        )}
      </ListCard>

      {shown && (
        <Modal
          title={auditAction(shown.action, language)}
          onClose={() => setShown(undefined)}
          footer={
            <Button variant="primary" onClick={() => setShown(undefined)}>
              {t.close}
            </Button>
          }
        >
          <DescriptionList
            items={[
              { label: t.audTime, value: formatDateTime(shown.at, language, true) },
              { label: t.kindUser, value: userOf(shown, t) },
              { label: t.project, value: shown.projectName && shown.projectName !== shown.projectId ? `${shown.projectName} (${shown.projectId})` : shown.projectId },
              { label: t.audTarget, value: <Target entry={shown} /> },
              ...(shown.detail ? [{ label: t.audChange, value: changeOf(shown.detail, t) }] : []),
              { label: t.audRequest, value: <span className="mono">{shown.action}</span> },
              { label: t.audResult, value: shown.status ? `${results[shown.result]} (${shown.status})` : results[shown.result] },
              ...(shown.errorCode ? [{ label: t.audErrorCode, value: <span className="mono">{shown.errorCode}</span> }] : []),
              ...(shown.count > 1 ? [{ label: t.audCount, value: fill(t.audPerMinute, { count: shown.count }) }] : []),
            ]}
          />
        </Modal>
      )}
    </>
  );
}

// Target is the name of what was changed with its ID under it, or only the ID.
function Target({ entry }: { entry: AuditEntry }) {
  if (!entry.targetName || entry.targetName === entry.targetId) {
    return <>{entry.targetId || "—"}</>;
  }
  return (
    <div className="cell-main">
      <span>{entry.targetName}</span>
      <span className="cell-sub mono">{entry.targetId}</span>
    </div>
  );
}

function resultNames(t: Messages) {
  return { ok: t.audOk, refused: t.audRefused, failed: t.audFailed, cancelled: t.audCancelled, unknown: t.audUnknown };
}

// A failed login with an ID nobody has names no user.
function userOf(entry: AuditEntry, t: Messages) {
  return entry.userId || t.audNobody;
}

function reasonOf(entry: AuditEntry, t: Messages) {
  if (entry.result === "cancelled") {
    return t.audLeft; // its error code only says what was cut off
  }
  const key = `error${entry.errorCode}` as keyof Messages;
  return entry.errorCode && key in t ? t[key] : entry.errorCode;
}

function changeOf(detail: string, t: Messages) {
  const names: Record<string, string> = {
    name: t.name,
    "role:admin": `${t.usrRole}: ${t.roleAdmin}`,
    "role:user": `${t.usrRole}: ${t.roleUser}`,
    "disabled:true": t.usrDisable,
    "disabled:false": t.usrEnable,
    "quota:none": t.dashQuotaUnset,
    "how:running": t.moveLive,
    "how:restart": t.moveRestart,
    "to:any": `${t.audToHost}: ${t.audAnyHost}`,
  };
  const labels = new Map([
    ["from", t.audFromHost],
    ["to", t.audToHost],
    ["vm", t.navVMs],
    ["volumes", t.navVolumes],
    ["snapshot", t.navSnapshots],
    ["iso", t.mediaIsoLabel],
    ["sizeGiB", t.volSize],
    ["ports", t.lbPort],
    ["targets", t.lbTargets],
  ]);
  const value = (key: string, text: string) => {
    switch (key) {
      case "sizeGiB":
        return `${text} GiB`;
      case "ports":
        return text.replace(/>/g, " → ").replace(/,/g, ", ");
      case "volumes":
      case "targets":
        return text.replace(/,/g, ", ");
    }
    return text;
  };
  return detail
    .split(" ")
    .map((part) => {
      const known = names[part] ?? quotaText.limit(t, part);
      const at = part.indexOf(":");
      const key = part.slice(0, Math.max(at, 0));
      return known ?? (labels.has(key) ? `${labels.get(key)}: ${value(key, part.slice(at + 1))}` : part);
    })
    .join(" · ");
}
