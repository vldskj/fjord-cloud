import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FolderOpen, Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../../api";
import type { ProjectSummary } from "../../api";
import { keys } from "../../app/queries";
import { fill, formatDateTime } from "../../format";
import { useI18n } from "../../i18n";
import { Alert, Breadcrumbs, Button, Empty, Field, Input, ListCard, Modal, Spinner, useSelection } from "../../ui";
import { BulkDeleteDialog, useDeleteFailureText, StaleAlert } from "../listParts";
import { usageTexts, useContentsText } from "./accountParts";

const PROJECT_ID = /^(?!public$)[a-z][a-z0-9]{0,19}$/;

export function Projects() {
  const { t, language, errorText } = useI18n();
  const queryClient = useQueryClient();
  const failureText = useDeleteFailureText();
  const contentsText = useContentsText();
  const projects = useQuery({ queryKey: keys.adminProjects, queryFn: ({ signal }) => api.admin.projects(signal), refetchInterval: 10000 });
  const [search, setSearch] = useState("");
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const all = projects.data ?? [];
  const query = search.trim().toLowerCase();
  const visible = all.filter((project) => !query || `${project.name} ${project.id}`.toLowerCase().includes(query));
  const selection = useSelection(visible, (project) => project.id);

  return (
    <>
      <Breadcrumbs crumbs={[{ label: t.navAccounts }, { label: t.navProjects }]} />
      {deleteError && <Alert tone="error">{deleteError}</Alert>}
      <StaleAlert query={projects} />
      <ListCard
        title={t.navProjects}
        count={projects.data ? all.length : undefined}
        actions={
          <>
            <Button
              icon={Trash2}
              disabled={selection.picked.length === 0 || selection.picked.some((project) => !project.contents)}
              onClick={() => {
                setDeleteError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button icon={Plus} variant="primary" onClick={() => setCreating(true)}>
              {t.prjCreate}
            </Button>
          </>
        }
        filters={
          <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
            <Search size={16} className="muted" aria-hidden />
            <Input type="search" aria-label={t.prjSearch} placeholder={t.prjSearch} value={search} onChange={(event) => setSearch(event.target.value)} />
          </div>
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
      >
        {projects.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : projects.isError && !projects.data ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(projects.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty icon={FolderOpen} title={t.prjEmpty} />
        ) : visible.length === 0 ? (
          <Empty title={t.noMatch} />
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input type="checkbox" aria-label={t.prjSelectAll} checked={selection.allPicked} onChange={selection.toggleAll} />
                  </th>
                  <th>{t.name}</th>
                  <th className="num">{t.prjMembers}</th>
                  <th className="num">{t.navVMs}</th>
                  <th className="num">{t.navContainers}</th>
                  <th className="num">{t.vcpu}</th>
                  <th className="num">{t.memory}</th>
                  <th className="num">{t.disk}</th>
                  <th>{t.prjCreatedAt}</th>
                </tr>
              </thead>
              <tbody>
                {visible.map((project) => (
                  <tr key={project.id} className={selection.isPicked(project) ? "is-selected" : undefined}>
                    <td className="col-check">
                      <input
                        type="checkbox"
                        aria-label={fill(t.vmSelect, { name: project.name })}
                        checked={selection.isPicked(project)}
                        onChange={() => selection.toggle(project)}
                      />
                    </td>
                    <td>
                      <div className="cell-main">
                        <Link to={`/admin/projects/${project.id}`}>{project.name}</Link>
                        <span className="cell-sub mono">{project.id}</span>
                      </div>
                    </td>
                    <td className="num">{project.memberCount}</td>
                    <td className="num">{project.contents?.vms ?? "—"}</td>
                    <td className="num">{project.contents?.containers ?? "—"}</td>
                    <td className="num">{usageTexts(project).cpu}</td>
                    <td className="num">{usageTexts(project).memory}</td>
                    <td className="num">{usageTexts(project).disk}</td>
                    <td className="muted">{formatDateTime(project.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </ListCard>
      {deleting && (
        <BulkDeleteDialog
          noun={t.nounProject}
          message={t.prjDeleteMessage}
          picks={selection.picked.map((project) => {
            const what = project.contents ? contentsText(project.contents) : "";
            return { id: project.id, name: project.name, detail: project.id, skip: what && fill(t.prjSkipContents, { what }) };
          })}
          skipTitle={t.prjSkipTitle}
          skipBody={t.prjSkipBody}
          remove={(pick) => api.admin.deleteProject(pick.id)}
          onDone={(failures) => {
            setDeleting(false);
            selection.clear();
            setDeleteError(failureText(failures));
            void queryClient.invalidateQueries({ queryKey: keys.adminProjects });
            void queryClient.invalidateQueries({ queryKey: keys.projects });
            void queryClient.invalidateQueries({ queryKey: keys.adminUsers }); // with the projects of each
          }}
          onClose={() => setDeleting(false)}
        />
      )}
      {creating && <ProjectDialog onClose={() => setCreating(false)} />}
    </>
  );
}

// ProjectDialog creates a project, or edits the given one.
export function ProjectDialog({ project, onClose }: { project?: ProjectSummary; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const [name, setName] = useState(project?.name ?? "");
  const [id, setId] = useState("");
  const [description, setDescription] = useState(project?.description ?? "");
  const save = useMutation({
    mutationFn: () => {
      const input = { name: name.trim(), description: description.trim() };
      return project ? api.admin.updateProject(project.id, input) : api.admin.createProject({ id, ...input });
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: keys.adminProjects });
      void queryClient.invalidateQueries({ queryKey: keys.projects });
      onClose();
    },
  });
  const valid = name.trim() !== "" && (project !== undefined || PROJECT_ID.test(id));

  return (
    <Modal
      title={project ? t.prjEditTitle : t.prjCreate}
      onClose={() => !save.isPending && onClose()}
      footer={
        <>
          <Button onClick={onClose} disabled={save.isPending}>
            {t.cancel}
          </Button>
          <Button type="submit" form="project-form" variant="primary" disabled={!valid} loading={save.isPending}>
            {project ? t.save : t.create}
          </Button>
        </>
      }
    >
      <form
        id="project-form"
        onSubmit={(event) => {
          event.preventDefault();
          if (valid && !save.isPending) {
            save.mutate();
          }
        }}
      >
        <fieldset className="stack plain-fieldset" disabled={save.isPending}>
          <Field label={t.name}>
            {(field) => <Input id={field} value={name} maxLength={64} autoComplete="off" onChange={(event) => setName(event.target.value)} />}
          </Field>
          {!project && (
            <Field label={t.prjId} hint={t.prjIdRule} error={id !== "" && !PROJECT_ID.test(id) ? t.prjIdRule : undefined}>
              {(field) => (
                <Input id={field} value={id} maxLength={20} autoComplete="off" autoCapitalize="none" spellCheck={false} onChange={(event) => setId(event.target.value)} />
              )}
            </Field>
          )}
          <Field label={t.prjDescription}>
            {(field) => (
              <Input id={field} value={description} maxLength={200} placeholder={t.sgOptional} autoComplete="off" onChange={(event) => setDescription(event.target.value)} />
            )}
          </Field>
          {save.isError && <Alert tone="error">{errorText(save.error)}</Alert>}
        </fieldset>
      </form>
    </Modal>
  );
}
