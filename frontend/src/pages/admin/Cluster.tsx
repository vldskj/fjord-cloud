import { useQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { api } from "../../api";
import { keys, useBackupsOn } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { statusTone, useI18n } from "../../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, PageHeader, Spinner } from "../../ui";

export function Cluster() {
  const { t, statusText, errorText } = useI18n();
  const preflight = useQuery({ queryKey: keys.preflight, queryFn: ({ signal }) => api.preflight(signal), refetchInterval: 15000 });
  const backupsOn = useBackupsOn();

  return (
    <>
      <PageHeader
        title={t.adminClusterTitle}
        subtitle={t.adminClusterSubtitle}
        badge={
          preflight.data && (
            <Badge tone={statusTone(preflight.data.status)} dot>
              {statusText(preflight.data.status)}
            </Badge>
          )
        }
        actions={
          <Button icon={RefreshCw} loading={preflight.isFetching} onClick={() => preflight.refetch()}>
            {t.adminRecheck}
          </Button>
        }
      />

      <Card title={t.adminChecks} description={t.adminChecksDesc} flush>
        {preflight.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : preflight.isError ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(preflight.error)}</Alert>
          </div>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>{t.adminCheckItem}</th>
                  <th>{t.status}</th>
                  <th>{t.adminCheckValue}</th>
                </tr>
              </thead>
              <tbody>
                {(preflight.data?.checks ?? []).map((check) => (
                  <tr key={check.name}>
                    <td className="mono">{check.name}</td>
                    <td>
                      <Badge tone={statusTone(check.status)} dot>
                        {statusText(check.status)}
                      </Badge>
                    </td>
                    <td className="muted" style={{ overflowWrap: "anywhere" }}>
                      {check.message}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>

      {backupsOn && <BackupStoreCard />}
    </>
  );
}

// BackupStoreCard shows the backup store: where it is, how full, when it was last checked, and whether its work is stuck.
function BackupStoreCard() {
  const { t, language, errorText } = useI18n();
  const store = useQuery({ queryKey: keys.backupStore, queryFn: ({ signal }) => api.admin.backupStore(signal), refetchInterval: 30000 });
  const view = store.data;
  const storage = { same: t.backupStorageSame, other: t.backupStorageOther, unknown: t.backupStorageUnknown };
  return (
    <Card title={t.backupStoreCard}>
      {store.isLoading ? (
        <Spinner label={t.loading} />
      ) : !view ? (
        <Alert tone="error">{errorText(store.error)}</Alert>
      ) : (
        <DescriptionList
          items={[
            { label: t.backupStoreKind, value: storage[view.storage] ?? view.storage },
            {
              label: t.backupStoreState,
              value: (
                <Badge tone={view.known ? "success" : "warning"} dot>
                  {view.known ? t.backupStoreReady : t.backupStoreNotChecked}
                </Badge>
              ),
            },
            ...(view.checkError ? [{ label: t.backupStoreError, value: <span style={{ overflowWrap: "anywhere" }}>{view.checkError}</span> }] : []),
            {
              label: t.backupStoreSpace,
              value: view.totalBytes ? fill(t.backupStoreSpaceOf, { free: formatBytes(view.freeBytes ?? 0), total: formatBytes(view.totalBytes) }) : "—",
            },
            { label: t.backupStoreReadLimit, value: view.readMiBps ? `${view.readMiBps} MiB/s` : "—" },
            { label: t.backupStoreWaiting, value: view.waiting === undefined ? "—" : fill(t.backupStoreWaitingCount, { n: view.waiting }) },
            { label: t.backupStoreChecked, value: view.checkedAt ? formatDateTime(view.checkedAt, language) : "—" },
            {
              label: t.backupStoreLine,
              value: view.stuck ? (
                <Badge tone="error" dot>
                  {fill(t.backupStoreStuckSince, { since: view.stuckSince ? formatDateTime(view.stuckSince, language) : "—" })}
                </Badge>
              ) : (
                t.backupStoreFlowing
              ),
            },
          ]}
        />
      )}
    </Card>
  );
}
