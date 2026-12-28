import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Plus } from "lucide-react";
import { useState } from "react";
import { useParams } from "react-router";
import { api } from "../../api";
import type { ProjectMember, ProjectSummary } from "../../api";
import { keys, untilRead, useKubernetesClusters } from "../../app/queries";
import { fill, formatDateTime } from "../../format";
import { quotaText, useI18n } from "../../i18n";
import { Alert, Badge, Button, Card, DescriptionList, Empty, Modal, PageHeader, Spinner, Switch, useSelection } from "../../ui";
import { Limited } from "../quotaParts";
import { CheckList, usageTexts } from "./accountParts";
import { ProjectDialog } from "./Projects";
import { QuotaDialog } from "./QuotaDialog";
import { StuckAccess } from "../kubernetesParts";
import { StaleAlert } from "../listParts";

export function ProjectDetail() {
  const { t, language, errorText } = useI18n();
  const { projectId = "" } = useParams();
  const project = useQuery({ queryKey: keys.adminProject(projectId), queryFn: ({ signal }) => api.admin.project(projectId, signal), refetchInterval: untilRead });
  const members = useQuery({ queryKey: keys.adminMembers(projectId), queryFn: ({ signal }) => api.admin.members(projectId, signal), refetchInterval: untilRead });
  const [dialog, setDialog] = useState<"edit" | "quota" | "add" | "remove">();
  const close = () => setDialog(undefined);
  const all = members.data ?? [];
  const selection = useSelection(all, (member) => member.id);
  const clusters = useKubernetesClusters(projectId, !!project.data?.contents?.kubernetesClusters);

  if (project.isLoading) {
    return <Empty title={<Spinner label={t.loading} />} />;
  }
  const shown = project.data;
  if (!shown) {
    return <Alert tone="error">{errorText(project.error)}</Alert>;
  }
  const { name, description, createdAt, contents, usage: amounts, quota } = shown;
  const { cpu, memory, disk } = usageTexts(shown);
  const usage: Array<[string, string | number]> = [
    [t.vcpu, cpu],
    [t.memory, memory],
    [t.disk, disk],
    [t.navVMs, contents?.vms ?? "—"],
    [t.navContainers, contents?.containers ?? "—"],
    // Not every console has them.
    ...(contents?.kubernetesClusters ? [[t.prjKubernetes, contents.kubernetesClusters] as [string, number]] : []),
    [t.navVolumes, contents?.volumes ?? "—"],
    [t.navSnapshots, contents?.snapshots ?? "—"],
    [t.navImages, contents?.images ?? "—"],
    [t.navVPCs, contents?.networks ?? "—"],
    [t.navLoadBalancers, contents?.loadBalancers ?? "—"],
    [t.navFloatingIps, contents?.floatingIps ?? "—"],
  ];
  // An API that knows quotas says how much of everything there is; these have no limit.
  const unlimited: Array<[string, number | undefined]> = [
    [t.navVolumes, contents?.volumes],
    [t.navImages, contents?.images],
    [t.navVPCs, contents?.networks],
    [t.navLoadBalancers, contents?.loadBalancers],
  ];
  return (
    <>
      <PageHeader
        title={name}
        crumbs={[{ label: t.navAccounts }, { label: t.navProjects, to: "/admin/projects" }, { label: name }]}
        actions={<Button onClick={() => setDialog("edit")}>{t.usrEdit}</Button>}
      />
      <StaleAlert query={project} />
      <Card>
        <DescriptionList
          items={[
            { label: t.prjId, value: <span className="mono">{projectId}</span> },
            { label: t.prjDescription, value: description },
            { label: t.prjCreatedAt, value: formatDateTime(createdAt, language) },
          ]}
        />
      </Card>
      <Card
        title={amounts && quota ? t.quotaUsageTitle : t.prjUsage}
        actions={amounts && quota && <Button onClick={() => setDialog("quota")}>{t.quotaEdit}</Button>}
      >
        <dl className="usage-grid">
          {amounts &&
            quota &&
            quotaText
              .resources(t)
              // Not every console has Kubernetes.
              .filter(({ resource }) => !resource.startsWith("kubernetes") || amounts[resource] || quota[resource] !== undefined)
              .map(({ resource, label }) => (
                <div className="cell-main" key={resource}>
                  <dt className="cell-sub">{label}</dt>
                  <dd>
                    <Limited resource={resource} usage={amounts} quota={quota} />
                  </dd>
                </div>
              ))}
          {(amounts && quota ? unlimited.map(([label, n]) => [label, n ?? "—"] as const) : usage).map(([label, value]) => (
            <div className="cell-main" key={label}>
              <dt className="cell-sub">{label}</dt>
              <dd className="usage-value">{value}</dd>
            </div>
          ))}
        </dl>
      </Card>
      <StuckAccess clusters={clusters.data ?? []} named />
      <Card
        title={
          <>
            {t.prjMembers} {members.isSuccess && <span className="list-card-count">({all.length})</span>}
          </>
        }
        actions={
          <>
            {selection.picked.length > 0 && <span className="muted small">{fill(t.prjMembersPicked, { n: selection.picked.length })}</span>}
            <Button disabled={selection.picked.length === 0} onClick={() => setDialog("remove")}>
              {t.prjRemove}
            </Button>
            <Button icon={Plus} variant="primary" disabled={!members.isSuccess} onClick={() => setDialog("add")}>
              {t.prjMemberAdd}
            </Button>
          </>
        }
        flush
      >
        {members.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : members.isError ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(members.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty title={t.prjNoMembers} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input type="checkbox" aria-label={t.vmSelectAll} checked={selection.allPicked} onChange={selection.toggleAll} />
                  </th>
                  <th>{t.name}</th>
                  <th>{t.prjAddedAt}</th>
                </tr>
              </thead>
              <tbody>
                {all.map((member) => (
                  <tr key={member.id} className={selection.isPicked(member) ? "is-selected" : undefined}>
                    <td className="col-check">
                      <input
                        type="checkbox"
                        aria-label={fill(t.vmSelect, { name: member.displayName })}
                        checked={selection.isPicked(member)}
                        onChange={() => selection.toggle(member)}
                      />
                    </td>
                    <td>
                      <div className="cell-main">
                        <span className="row">
                          {member.displayName}
                          {member.disabled && <Badge dot>{t.usrDisabled}</Badge>}
                        </span>
                        <span className="cell-sub mono">{member.id}</span>
                      </div>
                    </td>
                    <td className="muted">{formatDateTime(member.addedAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      {dialog === "edit" && <ProjectDialog project={shown} onClose={close} />}
      {dialog === "quota" && amounts && quota && <QuotaDialog project={shown} usage={amounts} quota={quota} onClose={close} />}
      {dialog === "add" && <AddMembers project={shown} members={all} onClose={close} />}
      {dialog === "remove" && <RemoveMembers project={shown} picks={selection.picked} onClose={close} />}
    </>
  );
}

function useRefreshMembers() {
  const queryClient = useQueryClient();
  return () => {
    void queryClient.invalidateQueries({ queryKey: keys.adminProjects }); // with each project and its members
    void queryClient.invalidateQueries({ queryKey: keys.adminUsers });
  };
}

function AddMembers({ project, members, onClose }: { project: ProjectSummary; members: ProjectMember[]; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const refresh = useRefreshMembers();
  const users = useQuery({ queryKey: keys.adminUsers, queryFn: ({ signal }) => api.admin.users(signal), refetchInterval: untilRead });
  const [picked, setPicked] = useState<string[]>([]);
  const add = useMutation({
    mutationFn: () => api.admin.addMembers(project.id, picked),
    onSuccess: onClose,
    onSettled: refresh,
  });
  const candidates = (users.data ?? [])
    .filter((user) => user.role === "user" && !user.disabled && !members.some((member) => member.id === user.id))
    .map((user) => ({ id: user.id, name: user.displayName }));
  return (
    <Modal
      title={t.prjMemberAdd}
      onClose={() => !add.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={add.isPending}>
            {t.cancel}
          </Button>
          <Button variant="primary" disabled={picked.length === 0} loading={add.isPending} onClick={() => add.mutate()}>
            {t.prjAdd}
          </Button>
        </>
      }
    >
      <fieldset className="stack plain-fieldset" disabled={add.isPending}>
        {users.isLoading ? (
          <Spinner label={t.loading} />
        ) : users.isError ? (
          <Alert tone="error">{errorText(users.error)}</Alert>
        ) : (
          <CheckList label={t.navUsers} options={candidates} picked={picked} onChange={setPicked} empty={t.prjNoCandidates} />
        )}
        {add.isError && <Alert tone="error">{errorText(add.error)}</Alert>}
      </fieldset>
    </Modal>
  );
}

function RemoveMembers({ project, picks: initialPicks, onClose }: { project: ProjectSummary; picks: ProjectMember[]; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const refresh = useRefreshMembers();
  // The list behind the dialog refreshes; what the user confirms does not change.
  const [picks] = useState(initialPicks);
  const [everybody, setEverybody] = useState(false);
  const [notRevoked, setNotRevoked] = useState<{ id: string; name: string; why: string }[]>([]);
  const hasClusters = project.contents?.kubernetesClusters !== 0; // or it is not known
  const clusters = useKubernetesClusters(project.id, hasClusters);
  const admins = (clusters.data ?? []).flatMap((k) => (k.access?.admins ?? []).map((admin) => ({ ...admin, cluster: k.name })));
  const unread = clusters.isError || (clusters.data ?? []).some((k) => k.access?.adminsUnknown !== false);
  const settled = () => {
    refresh();
    void queryClient.invalidateQueries({ queryKey: keys.kubernetesClusters(project.id) });
  };
  const revoke = useMutation({
    mutationFn: async () => {
      // Those there are now, and not those of when the dialog opened.
      const now = (await api.kubernetesClusters(project.id)).filter((k) => k.status !== "Deleting");
      // A second try leaves those alone where it worked: members may have got new ones there.
      const again = notRevoked.filter((item) => item.id !== "");
      const all = again.length > 0 ? now.filter((k) => again.some((item) => item.id === k.id)) : now;
      const results = await Promise.allSettled(all.map((k) => api.revokeKubeconfigs(project.id, k.id)));
      const failures = results.flatMap((result, i) =>
        result.status === "rejected" ? [{ id: all[i].id, name: all[i].name, why: errorText(result.reason) }] : [],
      );
      setNotRevoked(failures);
      if (failures.length === 0) {
        onClose();
      }
    },
    // The list could not be read. What is known from a first try stays.
    onError: (error) =>
      setNotRevoked((before) => (before.length > 0 ? before : [{ id: "", name: "", why: "" }]).map((item) => ({ ...item, why: errorText(error) }))),
    onSettled: settled,
  });
  const remove = useMutation({
    mutationFn: async () => {
      const results = await Promise.allSettled(picks.map((member) => api.admin.removeMember(project.id, member.id)));
      const failed = results.find((result) => result.status === "rejected");
      if (failed) {
        throw failed.reason;
      }
    },
    // Only then: removing them must not wait for anything a cluster does.
    onSuccess: () => (everybody ? revoke.mutate() : onClose()),
    onSettled: settled,
  });
  const busy = remove.isPending || revoke.isPending;
  return (
    <Modal
      title={t.prjMemberRemove}
      onClose={() => !busy && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={busy}>
            {remove.isSuccess ? t.close : t.cancel}
          </Button>
          {remove.isSuccess ? (
            <Button variant="danger" loading={revoke.isPending} onClick={() => revoke.mutate()}>
              {t.prjRevokeAgain}
            </Button>
          ) : (
            <Button variant="danger" loading={remove.isPending} disabled={remove.isError} onClick={() => remove.mutate()}>
              {t.prjRemove}
            </Button>
          )}
        </>
      }
    >
      <div className="stack">
        <p style={{ margin: 0 }}>{fill(t.prjRemoveMessage, { name: project.name })}</p>
        <ul className="pick-list">
          {picks.map((member) => (
            <li key={member.id}>
              <span className="cell-main">
                <strong>{member.displayName}</strong>
                <span className="cell-sub mono">{member.id}</span>
              </span>
            </li>
          ))}
        </ul>
        {hasClusters && (
          <>
            <Alert tone="warning">{t.prjRemoveKubeconfig}</Alert>
            <div>
              <strong>{t.prjOtherAdmins}</strong>
              {admins.length > 0 && (
                <div className="table-wrap" style={{ marginTop: 8 }}>
                  <table className="table">
                    <thead>
                      <tr>
                        <th>{t.nounCluster}</th>
                        <th>{t.name}</th>
                        <th>{t.prjAdminSubjects}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {admins.map((admin) => (
                        <tr key={`${admin.cluster}/${admin.name}`}>
                          <td>{admin.cluster}</td>
                          <td className="mono">{admin.name}</td>
                          <td className="mono">{admin.subjects.join(", ")}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
              <p className="muted small" style={{ margin: "8px 0 0" }}>
                {clusters.isLoading ? t.loading : unread ? t.prjAdminsUnknown : admins.length === 0 ? t.prjAdminsNone : t.prjAdminsNotAll}
              </p>
            </div>
            <fieldset className="plain-fieldset" disabled={busy || remove.isSuccess}>
              <Switch checked={everybody} onChange={setEverybody} label={t.prjRevokeAll} />
            </fieldset>
          </>
        )}
        {remove.isError && <Alert tone="error">{errorText(remove.error)}</Alert>}
        {notRevoked.length > 0 && (
          <Alert tone="error" title={t.prjRemovedOnly}>
            {notRevoked.map((item) => (
              <div key={item.id}>
                {item.name && `${item.name}: `}
                {item.why}
              </div>
            ))}
          </Alert>
        )}
      </div>
    </Modal>
  );
}
