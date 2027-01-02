import { useMutation } from "@tanstack/react-query";
import {
  Activity,
  Archive,
  Box,
  Boxes,
  Camera,
  FolderOpen,
  Gauge,
  Globe,
  HardDrive,
  History,
  Image as ImageIcon,
  KeyRound,
  LayoutDashboard,
  Network,
  Rows3,
  Server,
  Shield,
  SlidersHorizontal,
  Split,
  Users,
  X,
} from "lucide-react";
import type { LucideIcon } from "lucide-react";
import type { ReactNode } from "react";
import { createContext, useContext, useEffect } from "react";
import { Link, Navigate, NavLink, Outlet, useLocation, useNavigate, useParams } from "react-router";
import { api } from "../api";
import { languageOptions, useI18n } from "../i18n";
import type { Language } from "../i18n";
import { closeNotice, useNotices } from "../notices";
import { NotLoaded } from "../pages/listParts";
import { ActionMenu, Alert, Badge, Empty, IconButton, Select, Spinner, Switch } from "../ui";
import { Logo } from "../ui/Logo";
import { keys, useAPIGone, useBackupsOn, useContainersOn, useHealth, useKeyPairsOn, useKubernetesClusters, useKubernetesOn, useProjects, useSnapshotsOn } from "./queries";
import { useSession, useSetMe, withNext } from "./session";

const LAST_PROJECT_KEY = "fjord-project";

function readStorage(key: string): string | null {
  try {
    return window.localStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeStorage(key: string, value: string) {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // Preference not persisted; it still applies to this page.
  }
}

export function lastProjectId(): string {
  return readStorage(LAST_PROJECT_KEY) ?? "";
}

type Shell = { projectId: string; projectName: string };
const ShellContext = createContext<Shell>({ projectId: "", projectName: "" });

// useProject returns the project the console is working in: the one in the URL, or the last one used.
export function useProject() {
  return useContext(ShellContext);
}

export function projectPath(projectId: string, path = "") {
  return `/projects/${projectId}${path ? `/${path}` : ""}`;
}

// Notices tells what failed after its page was left.
function Notices() {
  const { t } = useI18n();
  const notices = useNotices();
  return notices.length === 0 ? null : (
    <div className="notices">
      {notices.map((notice) => (
        <Alert key={notice.id} tone="error" title={notice.title} action={<IconButton icon={X} label={t.close} onClick={() => closeNotice(notice.id)} />}>
          <div>{notice.reason}</div>
          <Link to={notice.to}>{t.showList}</Link>
        </Alert>
      ))}
    </div>
  );
}

export function Layout() {
  const { t, language, setLanguage, errorText } = useI18n();
  const snapshotsOn = useSnapshotsOn();
  const keyPairsOn = useKeyPairsOn();
  const backupsOn = useBackupsOn();
  const containersOn = useContainersOn();
  const kubernetesOn = useKubernetesOn();
  const params = useParams();
  const location = useLocation();
  const navigate = useNavigate();
  const projects = useProjects();
  const me = useSession();
  const setMe = useSetMe();
  const logout = useMutation({ mutationFn: api.logout, onSuccess: () => setMe(null) });
  const health = useHealth();
  const apiGone = useAPIGone();

  const adminMode = location.pathname === "/admin" || location.pathname.startsWith("/admin/");
  // An admin page about a project is no work in that project.
  const urlProjectId = adminMode ? "" : params.projectId ?? "";
  const remembered = lastProjectId();
  const fallbackProjectId =
    projects.data?.find((project) => project.id === remembered)?.id ?? projects.data?.[0]?.id ?? "";
  const projectId = urlProjectId || fallbackProjectId;
  // Clusters that are there stay in reach where no new ones can be made.
  const clusters = useKubernetesClusters(projectId ?? "", kubernetesOn === false).data;
  const projectName = projects.data?.find((project) => project.id === projectId)?.name ?? projectId;

  useEffect(() => {
    if (urlProjectId) {
      writeStorage(LAST_PROJECT_KEY, urlProjectId);
    }
  }, [urlProjectId]);

  if (adminMode && me.role !== "admin") {
    return <Navigate to="/" replace />;
  }

  function changeProject(nextProjectId: string) {
    // Stay in the same section (VMs, VPCs, …) of the new project; a VM or VPC of the old one does not exist there.
    const section = urlProjectId ? location.pathname.split("/")[3] ?? "" : "";
    navigate(projectPath(nextProjectId, section === "dashboard" ? "" : section));
  }

  const healthStatus = apiGone ? "offline" : health.data?.status ?? "";

  return (
    <ShellContext.Provider value={{ projectId, projectName }}>
      <div className="shell">
        <header className={adminMode ? "topbar topbar-admin" : "topbar"}>
          <div className="topbar-left">
            <NavLink to={projectId ? projectPath(projectId) : "/"} className="brand">
              <Logo label={t.appName} />
            </NavLink>
            {adminMode ? (
              <Badge tone="warning">{t.adminMode}</Badge>
            ) : (
            <label className="project-picker">
              <span className="topbar-hint">{t.project}</span>
              <Select
                aria-label={t.projectSelect}
                value={projectId}
                onChange={(event) => changeProject(event.target.value)}
                disabled={!projects.data || projects.data.length === 0}
              >
                {(projects.data ?? []).map((project) => (
                  <option key={project.id} value={project.id}>
                    {project.name}
                  </option>
                ))}
              </Select>
            </label>
            )}
          </div>
          <div className="topbar-right">
            {healthStatus && (
              <Badge
                tone={healthStatus === "ok" ? "success" : healthStatus === "degraded" ? "warning" : "error"}
                dot
                title={health.data?.version ? `fjord-api ${health.data.version}` : undefined}
              >
                <Activity size={12} aria-hidden />
                {healthStatus === "ok" ? t.apiOk : healthStatus === "degraded" ? t.apiDegraded : t.apiOffline}
              </Badge>
            )}
            {me.role === "admin" && (
              <Switch
                checked={adminMode}
                onChange={(on) => navigate(on ? "/admin/cluster" : projectId ? projectPath(projectId) : "/")}
                label={t.adminMode}
              />
            )}
            <Select
              aria-label={t.language}
              className="input select language-select"
              value={language}
              onChange={(event) => setLanguage(event.target.value as Language)}
            >
              {languageOptions.map((option) => (
                <option key={option.value} value={option.value}>
                  {option.label}
                </option>
              ))}
            </Select>
            <ActionMenu
              label={me.displayName}
              header={<span className="mono">{me.id}</span>}
              loading={logout.isPending}
              items={[
                { label: t.passwordChange, onSelect: () => navigate(withNext("/password", location)) },
                { label: t.logout, onSelect: () => logout.mutate() },
              ]}
            />
          </div>
        </header>
        <div className="shell-body">
          <nav className="sidebar" aria-label={t.navMain}>
            {!adminMode && projectId && (
              <>
                <NavItem to={projectPath(projectId)} icon={LayoutDashboard} end>
                  {t.navDashboard}
                </NavItem>
                <span className="nav-section">{t.navCompute}</span>
                <NavItem to={projectPath(projectId, "vms")} icon={Server}>
                  {t.navVMs}
                </NavItem>
                {containersOn && (
                  <NavItem to={projectPath(projectId, "containers")} icon={Box}>
                    {t.navContainers}
                  </NavItem>
                )}
                <NavItem to={projectPath(projectId, "images")} icon={ImageIcon}>
                  {t.navImages}
                </NavItem>
                {keyPairsOn !== false ? (
                  <NavItem to={projectPath(projectId, "key-pairs")} icon={KeyRound}>
                    {t.navKeyPairs}
                  </NavItem>
                ) : (
                  <PlannedItem icon={KeyRound}>{t.navKeyPairs}</PlannedItem>
                )}
                {(kubernetesOn || (clusters && clusters.length > 0)) && (
                  <>
                    <span className="nav-section">{t.navKubernetes}</span>
                    <NavItem to={projectPath(projectId, "kubernetes")} icon={Boxes}>
                      {t.kindClusters}
                    </NavItem>
                  </>
                )}
                <span className="nav-section">{t.navNetwork}</span>
                <NavItem to={projectPath(projectId, "vpcs")} icon={Network}>
                  {t.navVPCs}
                </NavItem>
                <NavItem to={projectPath(projectId, "subnets")} icon={Rows3}>
                  {t.navSubnets}
                </NavItem>
                <NavItem to={projectPath(projectId, "security-groups")} icon={Shield}>
                  {t.navSecurityGroups}
                </NavItem>
                <NavItem to={projectPath(projectId, "floating-ips")} icon={Globe}>
                  {t.navFloatingIps}
                </NavItem>
                <NavItem to={projectPath(projectId, "load-balancers")} icon={Split}>
                  {t.navLoadBalancers}
                </NavItem>
                <span className="nav-section">{t.navStorage}</span>
                <NavItem to={projectPath(projectId, "volumes")} icon={HardDrive}>
                  {t.navVolumes}
                </NavItem>
                {snapshotsOn !== false ? (
                  <NavItem to={projectPath(projectId, "snapshots")} icon={Camera}>
                    {t.navSnapshots}
                  </NavItem>
                ) : (
                  <PlannedItem icon={Camera}>{t.navSnapshots}</PlannedItem>
                )}
                {backupsOn !== false ? (
                  <NavItem to={projectPath(projectId, "backups")} icon={Archive}>
                    {t.navBackups}
                  </NavItem>
                ) : (
                  <PlannedItem icon={Archive}>{t.navBackups}</PlannedItem>
                )}
              </>
            )}
            {adminMode && (
              <>
                <NavItem to="/admin/cluster" icon={Gauge}>
                  {t.navCluster}
                </NavItem>
                <span className="nav-section">{t.navCatalog}</span>
                <NavItem to="/admin/machine-types" icon={SlidersHorizontal}>
                  {t.navMachineTypes}
                </NavItem>
                <NavItem to="/admin/images" icon={ImageIcon}>
                  {t.navPublicImages}
                </NavItem>
                <span className="nav-section">{t.navAccounts}</span>
                <NavItem to="/admin/projects" icon={FolderOpen}>
                  {t.navProjects}
                </NavItem>
                <NavItem to="/admin/users" icon={Users}>
                  {t.navUsers}
                </NavItem>
                <NavItem to="/admin/audit" icon={History}>
                  {t.navAudit}
                </NavItem>
              </>
            )}
          </nav>
          <main className="content">
            {logout.isError && <Alert tone="error">{errorText(logout.error)}</Alert>}
            {!adminMode && <NotLoaded query={health}>{t.healthNotLoaded}</NotLoaded>}
            {!urlProjectId || !projects.isSuccess || projects.data.some((project) => project.id === urlProjectId) ? (
              <Outlet />
            ) : projects.isFetching ? (
              <Empty title={<Spinner label={t.loading} />} />
            ) : (
              // Not there, or not theirs any more.
              <Empty title={t.errorPROJECT_NOT_FOUND}>
                <Link to="/">{t.backToDashboard}</Link>
              </Empty>
            )}
          </main>
        </div>
        <Notices />
      </div>
    </ShellContext.Provider>
  );
}

function NavItem({ to, icon: Icon, children, end }: { to: string; icon: LucideIcon; children: ReactNode; end?: boolean }) {
  return (
    <NavLink to={to} end={end} className={({ isActive }) => (isActive ? "nav-item nav-item-active" : "nav-item")}>
      <Icon size={18} aria-hidden />
      <span>{children}</span>
    </NavLink>
  );
}

// PlannedItem marks a menu entry for a feature that is not built yet. It is not a link.
function PlannedItem({ icon: Icon, children }: { icon: LucideIcon; children: ReactNode }) {
  const { t } = useI18n();
  return (
    <span className="nav-item nav-item-planned" title={t.navPlannedHint}>
      <Icon size={18} aria-hidden />
      <span>{children}</span>
      <Badge>{t.navPlanned}</Badge>
    </span>
  );
}
