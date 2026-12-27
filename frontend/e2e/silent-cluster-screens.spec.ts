import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// What the screens show of a cluster that did not answer in time, with the API answered here.

const createdAt = "2026-12-26T05:20:00Z";
const vm = { id: "x", projectId: "p", name: "web", imageId: "i", subnetId: "s", status: "Running", createdAt, cpu: 2, memoryBytes: 2 ** 32, rootDiskBytes: 2 ** 35, osType: "linux", firmware: "bios" };
const subnet = { id: "s", projectId: "p", networkId: "n", name: "app", cidr: "10.0.1.0/24", gateway: "10.0.1.1", type: "public", status: "Unknown", createdAt };
const network = { id: "n", projectId: "p", name: "vpc-one", cidr: "10.0.0.0/16", status: "Unknown", createdAt };
const read = { virtualMachine: vm, runtimeStatus: "Running", vmiPhase: "Running", vmiIp: "10.0.1.7", nodeName: "node-1", events: [], subnet, network, securityGroups: [], consoleAvailable: true };
const unread = { virtualMachine: { ...vm, status: "Unknown" }, runtimeStatus: "Unknown", vmiPhase: "", vmiIp: "", nodeName: "", events: [], subnet, network, securityGroups: [], stateUnread: true };
const stale = "최신 상태를 불러오지 못했습니다";

async function serve(page: Page, answers: Record<string, unknown>) {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, publicSubnets: true, floatingIps: true, snapshots: true, containers: false, kubernetes: false, unread: ["snapshots"], ...(answers["/health"] as object) } });
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "minji", displayName: "김민지", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "Platform" }],
      ...answers,
    };
    return route.fulfill({ json: { data: all[path] ?? [] } });
  });
}

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/silent-${name}.png` });
  }
};
const again = (page: Page) => page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));

test("a VM keeps what was read before while the cluster does not answer", async ({ page }) => {
  const answers: Record<string, unknown> = { "/projects/p/vms/x": read };
  await serve(page, answers);
  await page.goto("/projects/p/vms/x");
  await expect(page.getByText("10.0.1.7")).toBeVisible();
  await expect(page.getByText(stale)).toHaveCount(0);
  answers["/projects/p/vms/x"] = { ...unread, floatingIp: { id: "f", address: "192.0.2.7" } };
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByText("10.0.1.7")).toBeVisible();
  await expect(page.getByText("192.0.2.7")).toBeVisible(); // the database knows it
  await expect(page.getByRole("button", { name: "콘솔 연결", exact: true })).toBeEnabled();
  answers["/projects/p/vms/x"] = { ...read, runtimeStatus: "Stopped", vmiIp: "" };
  await again(page);
  await expect(page.getByText(stale)).toHaveCount(0);
  await expect(page.getByRole("button", { name: "시작", exact: true })).toBeEnabled();
});

test("a VM that was reverting does not stay so", async ({ page }) => {
  const answers: Record<string, unknown> = { "/projects/p/vms/x": { ...read, virtualMachine: { ...vm, status: "Reverting", revertingTo: "s" }, runtimeStatus: "Reverting", vmiIp: "" } };
  await serve(page, answers);
  await page.goto("/projects/p/vms/x");
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
  answers["/projects/p/vms/x"] = unread; // the revert has ended, and the cluster does not answer
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
});

test("a VM whose events alone could not be read is not without events", async ({ page }) => {
  await serve(page, { "/projects/p/vms/x": { ...read, events: null, stateUnread: true } });
  await page.goto("/projects/p/vms/x/events");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByText("실행 중")).toBeVisible();
  await expect(page.getByText("최근 이벤트가 없습니다")).toHaveCount(0);
});

test("buttons say that the state is not known, not that something is in the way", async ({ page }) => {
  const volume = { id: "v", projectId: "p", name: "data", sizeBytes: 2 ** 30, vmId: "x", status: "InUse", statusMessage: "", createdAt, stateUnread: true };
  const snapshot = { id: "s1", projectId: "p", name: "s1", source: "volume", volumeId: "v", volumeName: "data", sizeBytes: 2 ** 30, status: "Unknown", createdAt, stateUnread: true };
  const answers: Record<string, unknown> = { "/health": { unread: [] }, "/projects/p/vms": [{ ...vm, status: "Unknown" }], "/projects/p/vms/x": unread,
    "/projects/p/volumes": [volume], "/projects/p/volumes/v": volume, "/projects/p/snapshots": [snapshot] };
  await serve(page, answers);
  const take = page.getByRole("button", { name: "스냅샷 뜨기", exact: true });
  await page.goto("/projects/p/volumes/v");
  await expect(take).toBeDisabled();
  await expect(take).toHaveAttribute("title", stale);
  const detached = { ...volume, vmId: undefined, status: "Available" };
  answers["/projects/p/volumes"] = [detached];
  answers["/projects/p/volumes/v"] = detached;
  await page.reload();
  await expect(take).toHaveAttribute("title", stale);
  await expect(page.getByRole("button", { name: "스냅샷으로 되돌리기", exact: true })).toHaveAttribute("title", stale);
  await page.goto("/projects/p/vms/x/snapshots");
  await expect(take).toHaveAttribute("title", stale);
});

test("a VM that was never read is shown with what the database has", async ({ page }) => {
  await serve(page, { "/projects/p/vms/x": unread });
  await page.goto("/projects/p/vms/x");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("heading", { name: /web/ })).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: "IP" }).first()).toContainText("확인 안 됨");
  await shot(page, "vm");
  await page.goto("/projects/p/vms/x/events");
  await expect(page.getByText("최근 이벤트가 없습니다")).toHaveCount(0);
});

test("VPCs and subnets are neither ready nor in the way", async ({ page }) => {
  const image = { id: "i", name: "ubuntu", status: "Ready", format: "qcow2", scope: "public", createdAt };
  let asked = 0;
  await serve(page, { "/projects/p/networks": [network], "/projects/p/networks/n/subnets": [subnet], "/projects/p/images": [image] });
  page.on("request", (request) => { asked += request.url().endsWith("/projects/p/networks") ? 1 : 0; });
  await page.goto("/projects/p/vpcs");
  const row = page.getByRole("row").filter({ hasText: "vpc-one" });
  await expect(row).toContainText("확인 안 됨");
  await expect(page.getByRole("button", { name: "VPC 만들기" })).toBeEnabled();
  await row.getByRole("checkbox").check();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await shot(page, "vpcs");
  asked = 0;
  await expect.poll(() => asked, { timeout: 20_000 }).toBeGreaterThan(0); // it is asked again until it is known
  await page.goto("/projects/p/vpcs/n");
  await expect(page.getByRole("row").filter({ hasText: "10.0.1.0/24" })).toContainText("확인 안 됨");
  await page.goto("/projects/p/vms/new");
  await expect(page.getByRole("radio", { name: /app/ })).toBeEnabled();
});

test("a VM's address that could not be read is not taken for none", async ({ page }) => {
  const user = (id: string, privateIp: string) => ({ id, name: id, subnetId: "s", subnetName: "app", privateIp, securityGroups: [] });
  const group = { id: "g", projectId: "p", networkId: "n", networkName: "vpc-one", name: "group-one", createdAt, rules: [], containers: [] };
  const answers: Record<string, unknown> = { "/projects/p/security-groups/g": { ...group, vms: [user("vm-one", "")], addressesUnread: true } };
  await serve(page, answers);
  await page.goto("/projects/p/security-groups/g");
  await page.getByRole("tab", { name: /가상 머신/ }).click();
  const row = page.getByRole("row").filter({ hasText: "vm-one" });
  await expect(row).toContainText("확인 안 됨");
  await shot(page, "group");
  answers["/projects/p/security-groups/g"] = { ...group, vms: [user("vm-one", "")] };
  await again(page);
  await expect(row).toContainText("—");
});

test("a group says while its rules are being applied", async ({ page }) => {
  const group = { id: "g", projectId: "p", networkId: "n", networkName: "vpc-one", name: "group-one", createdAt, rules: [], vms: [], containers: [] };
  const answers: Record<string, unknown> = { "/projects/p/security-groups/g": { ...group, applying: true } };
  await serve(page, answers);
  await page.goto("/projects/p/security-groups/g");
  const applying = page.getByText("지운 규칙은 아직 열려 있을 수 있습니다");
  await expect(applying).toBeVisible();
  await shot(page, "group-applying");
  await page.reload(); // it is not only said to the one who made the change
  await expect(applying).toBeVisible();
  const unread = page.getByText("규칙이 적용되었는지 확인하지 못했습니다");
  answers["/projects/p/security-groups/g"] = { ...group, rulesUnread: true };
  await expect(unread).toBeVisible({ timeout: 10_000 }); // asked for again by itself, and soon
  await expect(applying).toBeHidden();
  await shot(page, "group-rules-unread");
  answers["/projects/p/security-groups/g"] = group;
  await again(page);
  await expect(unread).toBeHidden();
});

test("deleting many volumes shows how far it is", async ({ page }) => {
  const volumes = Array.from({ length: 20 }, (_, i) => ({ id: `v${i}`, projectId: "p", name: `disk-${i}`, sizeBytes: 2 ** 30, status: "Available", vmId: null, createdAt }));
  await serve(page, { "/projects/p/volumes": volumes });
  // One after the other.
  let turn = Promise.resolve();
  let deleted = 0;
  await page.route(/\/projects\/p\/volumes\/v\d+/, async (route) => {
    turn = turn.then(() => page.waitForTimeout(250));
    await turn;
    deleted++;
    await route.fulfill({ status: 204 });
  });
  await page.goto("/projects/p/volumes");
  await page.getByRole("checkbox", { name: "모두 선택" }).check();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: /20개/ }).click();
  await expect(dialog.getByRole("status")).toHaveText(/^([1-9]|1\d)\/20 완료$/);
  await shot(page, "volumes-progress");
  await expect(dialog).toBeHidden({ timeout: 15_000 });
  expect(deleted).toBe(20);
});

test("rules are deleted together, and all stay when that fails", async ({ page }) => {
  const rules = Array.from({ length: 70 }, (_, i) => ({ id: `r${i}`, direction: "inbound", protocol: "tcp", portMin: 8000 + i, portMax: 8000 + i, remoteCidr: "10.0.0.0/16", description: "", createdAt }));
  const group = { id: "g", projectId: "p", networkId: "n", networkName: "vpc-one", name: "group-one", createdAt, rules, vms: [], containers: [] };
  const answers: Record<string, unknown> = { "/projects/p/security-groups/g": group };
  await serve(page, answers);
  const asked: string[][] = [];
  await page.route("**/security-groups/g/rules/**", async (route) => {
    asked.push((route.request().postDataJSON() as { ruleIds: string[] }).ruleIds);
    if (asked.length === 1) {
      return route.fulfill({ status: 502, json: { error: { code: "SECURITY_GROUP_PROVISION_FAILED", message: "no" } } });
    }
    answers["/projects/p/security-groups/g"] = { ...group, rules: [] };
    return route.fulfill({ status: 204 });
  });
  await page.goto("/projects/p/security-groups/g");
  const dialog = page.getByRole("dialog");
  const deleteAll = async () => {
    await page.getByRole("checkbox", { name: "모두 선택" }).check();
    await page.getByRole("button", { name: "삭제", exact: true }).click();
    await dialog.getByRole("button", { name: /70개/ }).click();
    await expect(dialog).toBeHidden();
  };
  await deleteAll();
  await expect(page.getByRole("alert")).toHaveCount(1);
  await expect(page.getByRole("alert")).toContainText(/^규칙 70개를 삭제하지 못했습니다: /);
  await expect(page.getByRole("alert")).not.toContainText("80");
  await shot(page, "rules-failed");
  await expect(page.getByRole("row")).toHaveCount(71);
  await deleteAll();
  await expect(page.getByText("8069")).toHaveCount(0);
  expect(asked.map((ids) => ids.length)).toEqual([70, 70]);
});

test("snapshots say what is not known", async ({ page }) => {
  const snapshot = (id: string, status: string) => ({ id, projectId: "p", name: id, source: "volume", volumeId: "v", volumeName: "data", sizeBytes: 2 ** 30, status, createdAt, stateUnread: true });
  await serve(page, { "/projects/p/snapshots": [snapshot("old", "Ready"), snapshot("new", "Unknown")], "/projects/p/snapshots/new": snapshot("new", "Unknown") });
  await page.goto("/projects/p/snapshots");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("row").filter({ hasText: "new" })).toContainText("확인 안 됨");
  await expect(page.getByRole("row").filter({ hasText: "old" })).toContainText("사용 가능");
  await shot(page, "snapshots");
  await page.goto("/projects/p/snapshots/new");
  await expect(page.getByText(stale).first()).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: "확인 안 됨" })).toHaveCount(2);
});

const container = { id: "x", projectId: "p", networkId: "n", networkName: "vpc-one", subnetName: "app", subnetType: "public", name: "api", image: "nginx:1.27",
  cpuMillis: 500, memoryBytes: 2 ** 29, diskBytes: 2 ** 33, privateIp: "10.0.1.9", restartPolicy: "always", command: [], env: [], securityGroups: [],
  floatingIp: null, createdAt, status: "Running", reason: "", message: "", exitCode: null, restartCount: 4, startedAt: createdAt, finishedAt: null };
const unreadContainer = { ...container, status: "Unknown", restartCount: 0, startedAt: null, stateUnread: true };

test("containers are shown without their state, and one that was read keeps it", async ({ page }) => {
  const answers: Record<string, unknown> = { "/health": { containers: true }, "/projects/p/containers": [unreadContainer], "/projects/p/containers/x": unreadContainer };
  await serve(page, answers);
  await page.goto("/projects/p/containers");
  const row = page.getByRole("row").filter({ hasText: "nginx:1.27" });
  await expect(row).toContainText("확인 안 됨");
  await expect(row).toContainText("10.0.1.9");
  await expect(page.getByText(stale)).toBeVisible();
  await page.goto("/projects/p/containers/x");
  await expect(page.locator(".dl-row").filter({ hasText: "확인 안 됨" })).toHaveCount(2); // started, restarts
  await expect(page.getByRole("button", { name: "중지", exact: true })).toBeDisabled();
  await expect(page.getByRole("button", { name: "다시 시작", exact: true })).toBeDisabled();
  await shot(page, "container");
  answers["/projects/p/containers/x"] = container;
  await again(page);
  await expect(page.getByText("실행 중")).toBeVisible();
  await expect(page.getByText(stale)).toHaveCount(0);
  answers["/projects/p/containers/x"] = unreadContainer;
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByText("실행 중")).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: "다시 시작" })).toContainText("4");
});

test("a container read as stopped can be started while the cluster does not answer", async ({ page }) => {
  const stopped = { ...container, status: "Stopped", restartCount: 0, startedAt: null };
  const stopping = { ...stopped, status: "Stopping", stateUnread: true };
  const answers: Record<string, unknown> = { "/health": { containers: true }, "/projects/p/containers": [stopped], "/projects/p/containers/x": stopped };
  const unread = () => Object.assign(answers, { "/projects/p/containers": [stopping], "/projects/p/containers/x": stopping });
  await serve(page, answers);
  const row = page.getByRole("row").filter({ hasText: "nginx:1.27" });
  const start = page.getByRole("button", { name: "시작", exact: true });
  await page.goto("/projects/p/containers");
  await expect(row).toContainText("중지됨");
  await page.goto("/projects/p/containers/x");
  await expect(start).toBeEnabled();
  unread();
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(start).toBeEnabled();
  // Not read as stopped before: it may still be stopping.
  await page.reload();
  await expect(page.getByText(stale)).toBeVisible();
  await expect(start).toBeDisabled();
  await page.goto("/projects/p/containers");
  await expect(row).toContainText("중지하는 중");
  answers["/projects/p/containers"] = [stopped];
  await again(page);
  await expect(row).toContainText("중지됨");
  unread();
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(row).toContainText("중지됨");
});

test("clusters are shown without their state, and nothing that depends on it is offered", async ({ page }) => {
  const worker = { id: "k-a", version: "v1.36.8", status: "Ready", reason: "", createdAt };
  const cluster = { id: "x", projectId: "p", networkId: "n", networkName: "vpc-one", subnetId: "s", subnetName: "app", name: "prod", version: "v1.36.8", runningVersion: "",
    privateIp: "10.0.1.50", machineTypeId: "small", workerSize: { cpu: 2, memoryBytes: 2 ** 32, rootDiskBytes: 2 ** 35 }, workerCount: 1, workers: [worker],
    status: "Unknown", message: "", workersWait: "", workerCountChange: "none", createdAt, stateUnread: true };
  let asked = 0;
  await serve(page, { "/health": { kubernetes: true, kubernetesVersions: ["v1.37.4", "v1.36.8"] }, "/projects/p/kubernetes-clusters": [cluster], "/projects/p/kubernetes-clusters/x": cluster });
  page.on("request", (request) => { asked += request.url().endsWith("/kubernetes-clusters/x") ? 1 : 0; });
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByRole("row").filter({ hasText: "10.0.1.50" })).toContainText("확인 안 됨");
  await page.goto("/projects/p/kubernetes/x");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("button", { name: "업그레이드", exact: true })).toBeDisabled();
  await expect(page.getByRole("button", { name: "워커 수 변경", exact: true })).toBeDisabled();
  await expect(page.getByText("업그레이드 중")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await shot(page, "cluster");
  // It is not taken for one that changes, which is asked for every 4 seconds.
  asked = 0;
  await page.waitForTimeout(6000);
  expect(asked).toBe(0);
});

test("load balancers and floating IPs that could not be read are not being made", async ({ page }) => {
  const target = { vmId: "x", vmName: "web", containerId: "", containerName: "", privateIp: "", status: "unknown", blockedBySecurityGroup: false };
  const ip = { id: "f", projectId: "p", address: "192.0.2.7", status: "Unknown", createdAt, target: { type: "load_balancer", id: "x", name: "front", networkId: "n", networkName: "vpc-one", privateIp: "10.0.1.20" } };
  const lb = { id: "x", projectId: "p", networkId: "n", networkName: "vpc-one", subnetId: "s", subnetName: "app", name: "front", privateIp: "10.0.1.20", status: "Unknown", addressesUnread: true,
    listeners: [{ port: 80, targetPort: 8080, algorithm: "round_robin", allowedCidrs: [], targets: [target] }], floatingIp: { id: "f", address: ip.address }, createdAt };
  await serve(page, { "/projects/p/load-balancers": [lb], "/projects/p/load-balancers/x": lb, "/projects/p/floating-ips": [ip] });
  for (const [path, address] of [["load-balancers", "10.0.1.20"], ["floating-ips", ip.address]]) {
    await page.goto(`/projects/p/${path}`);
    await expect(page.getByRole("row").filter({ hasText: address })).toContainText("확인 안 됨");
    await expect(page.getByText(stale)).toBeVisible();
  }
  await page.goto("/projects/p/load-balancers/x");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: ip.address })).toContainText("확인 안 됨");
  await expect(page.getByRole("row").filter({ has: page.getByRole("link", { name: "web" }) })).toContainText("확인 안 됨");
  await shot(page, "lb");
});
