import { readFile } from "node:fs/promises";
import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The Kubernetes screens with the API answered here: what they send, and how they show each state. That clusters
// really run is tested by backend/e2e.
const createdAt = "2026-12-26T11:14:00Z";
const GB = 1024 ** 3;

const inDays = (days: number) => new Date(Date.now() + days * 24 * 60 * 60 * 1000).toISOString();

type Worker = { id: string; version: string; status: string; reason: string; createdAt: string };
type Cluster = Record<string, unknown> & { id: string; name: string; status: string; version: string; workerCount: number; workers: Worker[] };

const worker = (id: string, status = "Ready", version = "v1.36.0"): Worker => ({ id, version, status, reason: "", createdAt });

const cluster = (name: string, fields: Partial<Cluster> = {}): Cluster => ({
  id: `k8s-${name}`, projectId: "p", networkId: "net-1", networkName: "app", subnetId: "pub", subnetName: "web", name,
  version: "v1.36.0", runningVersion: "v1.36.0", privateIp: "10.20.1.50", machineTypeId: "small",
  workerSize: { cpu: 2, memoryBytes: 4 * GB, rootDiskBytes: 40 * GB }, workerCount: 2, workers: [worker(`${name}-a`), worker(`${name}-b`)],
  status: "Running", message: "", storage: "", workersWait: "", workerCountChange: "any", createdAt,
  access: { mine: null, stuck: [], admins: [], adminsUnknown: false, unchecked: false, removed: [] }, ...fields,
});

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
};

async function serve(page: Page, clusters: Cluster[], health: Record<string, unknown> = {}) {
  const state = { clusters, calls: [] as { call: string; body?: unknown }[], refuse: "", role: "user", maintenance: undefined as { script?: string; since: string } | undefined };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, status = 200) => route.fulfill({ status, json: { data } });
    if (method !== "GET") {
      state.calls.push({ call: `${method} ${path}`, body: request.postDataJSON() ?? undefined });
      if (state.refuse) {
        return route.fulfill({ status: 409, json: { error: { code: state.refuse, message: "", maintenance: state.maintenance } } });
      }
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, publicSubnets: true, kubernetes: true, kubernetesVersions: ["v1.37.0", "v1.36.0"], ...health } });
    }
    if (path === "/auth/me") {
      return reply({ id: "minji", displayName: "김민지", role: state.role, mustChangePassword: false });
    }
    if (path === "/projects") {
      return reply([{ id: "p", name: "Platform" }]);
    }
    if (path === "/machine-types") {
      const size = (id: string, cpu: number, memory: number, disk: number) => ({ id, name: id, cpu, memoryBytes: memory * GB, rootDiskBytes: disk * GB, enabled: true });
      return reply([size("tiny", 1, 1, 10), size("small", 2, 4, 40), size("medium", 4, 8, 80)]);
    }
    if (path === "networks") {
      const network = { projectId: "p", status: "Ready", createdAt };
      return reply([
        { ...network, id: "net-1", name: "app", cidr: "10.20.0.0/16" },
        { ...network, id: "net-2", name: "lab", cidr: "10.30.0.0/16" },
      ]);
    }
    if (/^networks\/net-\d\/subnets$/.test(path)) {
      const subnet = { networkId: path.split("/")[1], projectId: "p", gateway: "", status: "Ready", createdAt };
      const closed = { ...subnet, id: `priv-${subnet.networkId}`, name: "db", cidr: "10.20.2.0/24", type: "private" };
      return reply(subnet.networkId === "net-1" ? [closed, { ...subnet, id: "pub", name: "web", cidr: "10.20.1.0/24", type: "public" }] : [closed]);
    }
    if (path === "kubernetes-clusters" && method === "POST") {
      const made = cluster(request.postDataJSON().name, { ...request.postDataJSON(), status: "Creating", runningVersion: "", workers: [] });
      state.clusters.push(made);
      return reply(made, 201);
    }
    if (path === "kubernetes-clusters") {
      return reply(state.clusters);
    }
    const [, id, action] = /^kubernetes-clusters\/([^/]+)(?:\/(.*))?$/.exec(path) ?? [];
    const found = state.clusters.find((item) => item.id === id);
    if (id && !found) {
      return route.fulfill({ status: 404, json: { error: { code: "KUBERNETES_CLUSTER_NOT_FOUND", message: "" } } });
    }
    if (found && action === "kubeconfig") {
      found.access = { mine: { expiresAt: inDays(90) }, stuck: [], admins: [], adminsUnknown: false, unchecked: false, removed: [] };
      return route.fulfill({ contentType: "application/yaml", body: "kind: Config\n" });
    }
    if (found && method === "DELETE") {
      state.clusters = state.clusters.filter((item) => item !== found);
    } else if (found && action === "version") {
      Object.assign(found, request.postDataJSON(), { status: "Upgrading", workerCountChange: "none" });
    } else if (found && action === "worker-count") {
      Object.assign(found, request.postDataJSON());
    }
    return reply(found ?? [], found && method !== "GET" ? 202 : 200);
  });
  return state;
}

const field = (page: Page, name: string) => page.getByLabel(name, { exact: true });
const menu = (page: Page) => page.getByRole("navigation", { name: "주 메뉴" });

test("the list shows how clusters are, and deletes the checked ones", async ({ page }) => {
  const state = await serve(page, [
    cluster("prod"),
    cluster("staging", { status: "Upgrading", version: "v1.37.0", runningVersion: "v1.37.0", workers: [worker("s-a"), worker("s-b"), worker("s-c", "Creating", "v1.37.0")] }),
    cluster("dev", { status: "Creating", runningVersion: "", workers: [] }),
    cluster("broken", { status: "Error", message: "TenantControlPlane is not ready", privateIp: "10.20.1.53" }),
  ]);
  await page.goto("/projects/p");
  await expect(menu(page).getByText("쿠버네티스", { exact: true })).toBeVisible();
  await menu(page).getByRole("link", { name: "클러스터" }).click();
  await expect(page.getByRole("heading", { name: "클러스터", exact: true })).toBeVisible();
  const row = (name: string) => page.getByRole("row").filter({ has: page.getByRole("link", { name, exact: true }) });
  await expect(row("prod")).toContainText("실행 중");
  await expect(row("prod")).toContainText("2대");
  await expect(row("staging")).toContainText("업그레이드 중");
  await expect(row("staging")).not.toContainText("준비됨"); // the third is only there for the upgrade
  await expect(row("dev")).toContainText("2대 중 0대 준비됨");
  await expect(row("broken")).toContainText("클러스터 API가 응답하지 않습니다");
  await expect(page.getByText("TenantControlPlane")).toHaveCount(0);

  await page.getByRole("searchbox").fill("1.53");
  await expect(page.getByRole("checkbox", { name: /선택$/ })).toHaveCount(2);
  await page.getByRole("searchbox").fill("");
  await page.getByRole("checkbox", { name: "dev 선택" }).check();
  await page.getByRole("checkbox", { name: "broken 선택" }).check();
  await shot(page, "k8s-list");
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("워커 2대")).toHaveCount(2);
  await shot(page, "k8s-delete");
  await dialog.getByRole("button", { name: "2개 삭제" }).click();
  await expect(dialog).toBeHidden();
  expect(state.calls.map((item) => item.call).sort()).toEqual(["DELETE kubernetes-clusters/k8s-broken", "DELETE kubernetes-clusters/k8s-dev"]);
  await expect(row("dev")).toHaveCount(0);
});

test("a new cluster takes only what the API does", async ({ page }) => {
  const state = await serve(page, []);
  await page.goto("/projects/p/kubernetes/new");
  await expect(field(page, "버전")).toHaveValue("v1.37.0");
  await expect(field(page, "서브넷").getByRole("option")).toHaveText(["web (10.20.1.0/24)"]);
  await expect(page.getByRole("radio", { name: /tiny/ })).toBeDisabled();
  await expect(page.getByRole("radio", { name: /small/ })).toBeChecked();
  const make = page.getByRole("button", { name: "클러스터 만들기" });
  await expect(make).toBeDisabled();

  await field(page, "VPC").selectOption({ label: "lab (10.30.0.0/16)" });
  await expect(page.getByText("이 VPC에 퍼블릭 서브넷이 없습니다")).toBeVisible();
  await field(page, "VPC").selectOption({ label: "app (10.20.0.0/16)" });
  for (const bad of ["1prod", "Prod", "prod-"]) {
    await field(page, "이름").fill(bad);
    await expect(make).toBeDisabled();
  }
  await field(page, "이름").fill("prod");
  for (const bad of ["", "-1", "1.5", "256"]) {
    await field(page, "워커 수").fill(bad);
    await expect(page.getByText("0에서 255 사이의 정수")).toBeVisible();
    await expect(make).toBeDisabled();
  }
  await page.getByText("medium", { exact: true }).click();
  await field(page, "워커 수").fill("12");
  await expect(page.getByText("960 GiB")).toBeVisible();
  await shot(page, "k8s-create");

  state.refuse = "KUBERNETES_NAME_TAKEN";
  await make.click();
  await expect(page.getByText("이 프로젝트에 같은 이름의 클러스터가 이미 있습니다")).toBeVisible();
  state.refuse = "";
  await make.click();
  await expect(page).toHaveURL(/\/kubernetes\/k8s-prod$/);
  expect(state.calls.at(-1)).toEqual({
    call: "POST kubernetes-clusters",
    body: { name: "prod", version: "v1.37.0", subnetId: "pub", machineTypeId: "medium", workerCount: 12 },
  });
  await expect(page.getByText("12대 중 0대 준비됨")).toBeVisible();
  await expect(page.getByRole("button", { name: "kubeconfig 받기" })).toBeDisabled();
});

test("a cluster's page tells how long the kubeconfig works, and whose could not be revoked", async ({ page }) => {
  const access = (fields: object) => ({ access: { mine: null, stuck: [], admins: [], adminsUnknown: false, unchecked: false, removed: [], ...fields } });
  await serve(page, [
    cluster("none"),
    cluster("fine", access({ mine: { expiresAt: inDays(60) } })),
    cluster("soon", access({ mine: { expiresAt: inDays(10) } })),
    cluster("over", access({ mine: { expiresAt: inDays(-1) } })),
    cluster("unread", { access: null }),
    cluster("stuck", access({ stuck: [
      { userId: "", displayName: "", reason: "UNREACHABLE", by: "" },
      { userId: "jisu", displayName: "박지수", reason: "REFUSED", by: "keep-rbac" },
      { userId: "minji", displayName: "김민지", reason: "PENDING", by: "" },
    ] })),
    cluster("restored", access({ stuck: [{ userId: "", displayName: "", reason: "RESTORED", by: "" }], unchecked: true, removed: ["fjord-ghost-user"] })),
    cluster("unchecked", access({ unchecked: true })),
  ]);
  const again = page.getByRole("button", { name: "다시 발급" });
  const mine = page.locator("dl > div").filter({ hasText: "내 kubeconfig" });
  for (const [name, text, can] of [["none", "받은 적 없음", 0], ["fine", "까지", 1], ["soon", "곧 만료", 1], ["over", "만료됨", 0], ["unread", "—", 0]] as const) {
    await page.goto(`/projects/p/kubernetes/k8s-${name}`);
    await expect(mine).toContainText(text);
    await expect(again).toHaveCount(can);
    await expect(page.getByText("아직 끊지 못한 kubeconfig")).toHaveCount(0);
    await shot(page, `k8s-mine-${name}`);
  }
  await page.goto("/projects/p/kubernetes/k8s-stuck");
  await expect(page.getByText("박지수의 것입니다. 클러스터의 정책 keep-rbac에 막혔습니다")).toBeVisible();
  await expect(page.getByText("관리자 인증서입니다. 클러스터가 응답하지 않아")).toBeVisible();
  await expect(page.getByText("김민지의 것입니다. 끊는 중입니다.")).toBeVisible();
  await shot(page, "k8s-stuck");
  await page.goto("/projects/p/kubernetes/k8s-restored");
  await expect(page.getByText("관리자 인증서입니다. 클러스터가 관리자 권한을 되돌려 놓고 있습니다")).toBeVisible();
  await expect(page.getByText("계정을 모두 확인하지는 못했습니다")).toBeVisible();
  await expect(page.getByText("멤버의 것이 아닌 계정을 지웠습니다")).toBeVisible();
  await expect(page.getByText("fjord-ghost-user")).toBeVisible();
  await shot(page, "k8s-restored");
  await page.goto("/projects/p/kubernetes/k8s-unchecked");
  await expect(page.getByText("끊어야 할 kubeconfig가 더 있는지 확인하지 못했습니다")).toBeVisible();
});

test("a cluster that an administrator works on is not upgraded or deleted", async ({ page }) => {
  const state = await serve(page, [cluster("prod")]);
  state.refuse = "KUBERNETES_MAINTENANCE";
  state.maintenance = { since: createdAt };
  const dialog = page.getByRole("dialog");
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await page.getByRole("button", { name: "업그레이드" }).click();
  await dialog.getByRole("button", { name: "업그레이드" }).click();
  await expect(dialog.getByRole("alert")).toContainText("클러스터를 점검하고 있습니다");
  const tryToDelete = async () => {
    await page.goto("/projects/p/kubernetes/k8s-prod");
    await page.getByRole("button", { name: "삭제", exact: true }).click();
    await dialog.getByRole("button", { name: "1개 삭제" }).click();
  };
  await tryToDelete();
  await expect(page.getByRole("alert")).toContainText(/관리자가 2026.*부터 클러스터를 점검하고 있습니다/);
  state.maintenance = { since: createdAt, script: "restore-cluster.sh" };
  state.clusters[0].maintenance = state.maintenance;
  await tryToDelete();
  await expect(page.getByRole("alert")).toContainText(/2026.*부터 restore-cluster.sh가 이 클러스터에서 작업/);
  await expect(page.getByText("업그레이드와 삭제는 끝난 뒤에")).toBeVisible();
  await shot(page, "k8s-maintenance");
  // One that was being deleted already waits.
  Object.assign(state.clusters[0], { status: "Deleting" });
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("삭제는 점검이 끝나면 이어집니다")).toBeVisible();
  await expect(page.getByText("restore-cluster.sh의 작업입니다")).toBeVisible();
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("관리자가 클러스터를 점검하고 있습니다")).toBeVisible();
  await shot(page, "k8s-maintenance-list");
});

test("an admin revokes every kubeconfig of a cluster", async ({ page }) => {
  const state = await serve(page, [cluster("prod")]);
  const open = page.getByRole("button", { name: "모든 kubeconfig 끊기" });
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByRole("button", { name: "kubeconfig 받기" })).toBeVisible();
  await expect(open).toHaveCount(0);
  state.role = "admin";
  await page.reload();
  await open.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("멤버 모두가 kubeconfig를 새로 받아야 합니다")).toBeVisible();
  await shot(page, "k8s-revoke-all");
  state.refuse = "KUBERNETES_CLUSTER_DELETING";
  await dialog.getByRole("button", { name: "끊기" }).click();
  await expect(dialog.getByRole("alert")).toBeVisible();
  state.refuse = "";
  await dialog.getByRole("button", { name: "끊기" }).click();
  await expect(dialog).toHaveCount(0);
  expect(state.calls.map((item) => item.call)).toEqual(Array(2).fill("DELETE kubernetes-clusters/k8s-prod/kubeconfigs"));
});

test("a cluster's page changes workers, upgrades and hands out the kubeconfig", async ({ page }) => {
  const state = await serve(page, [cluster("prod")], { kubernetesVersions: ["v1.38.0", "v1.37.0", "v1.36.0"] });
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("https://10.20.1.50:6443")).toBeVisible();
  await expect(page.getByText("128 MiB", { exact: true })).toBeVisible();
  await shot(page, "k8s-detail");
  const dialog = page.getByRole("dialog");

  await page.getByRole("button", { name: "kubeconfig 받기" }).click();
  await shot(page, "k8s-kubeconfig");
  const downloading = page.waitForEvent("download");
  await dialog.getByRole("button", { name: "받기", exact: true }).click();
  const file = await downloading;
  expect(file.suggestedFilename()).toBe("prod.yaml");
  expect(await readFile(await file.path(), "utf8")).toBe("kind: Config\n");
  await expect(dialog).toBeHidden();
  expect(state.calls.at(-1)).toEqual({ call: "POST kubernetes-clusters/k8s-prod/kubeconfig", body: { renew: false } });

  // Reissuing ends the ones before.
  await page.getByRole("button", { name: "다시 발급" }).click();
  await expect(dialog.getByText("전에 받은 내 kubeconfig는 모두 쓸 수 없게 됩니다.")).toBeVisible();
  await shot(page, "k8s-kubeconfig-again");
  const again = page.waitForEvent("download");
  await dialog.getByRole("button", { name: "다시 발급" }).click();
  await again;
  await expect(dialog).toBeHidden();
  expect(state.calls.at(-1)).toEqual({ call: "POST kubernetes-clusters/k8s-prod/kubeconfig", body: { renew: true } });

  await page.getByRole("button", { name: "워커 수 변경" }).click();
  const change = dialog.getByRole("button", { name: "변경", exact: true });
  await expect(change).toBeDisabled();
  await field(page, "워커 수").fill("0");
  await expect(dialog.getByText("워커 2대를 지웁니다")).toBeVisible();
  await shot(page, "k8s-count");
  await field(page, "워커 수").fill("3");
  await expect(dialog.getByText("지웁니다")).toHaveCount(0);
  state.refuse = "KUBERNETES_UPGRADING"; // somebody else began one
  await change.click();
  await expect(dialog.getByText("업그레이드 중에는 워커 수를 바꿀 수 없습니다")).toBeVisible();
  state.refuse = "";
  await change.click();
  await expect(dialog).toBeHidden();
  expect(state.calls.at(-1)).toEqual({ call: "PUT kubernetes-clusters/k8s-prod/worker-count", body: { workerCount: 3 } });

  await page.getByRole("button", { name: "업그레이드", exact: true }).click();
  await expect(dialog.getByText("v1.36.0 → v1.37.0")).toBeVisible(); // not v1.38.0: one minor version at a time
  await expect(dialog.getByRole("combobox")).toHaveCount(0);
  await shot(page, "k8s-upgrade");
  await dialog.getByRole("button", { name: "업그레이드" }).click();
  await expect(dialog).toBeHidden();
  expect(state.calls.at(-1)).toEqual({ call: "PUT kubernetes-clusters/k8s-prod/version", body: { version: "v1.37.0" } });
  await expect(page.getByText("업그레이드 중에는 바꿀 수 없습니다")).toBeVisible();
  await expect(page.getByRole("button", { name: "워커 수 변경" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "업그레이드", exact: true })).toBeDisabled();
  await shot(page, "k8s-upgrading");

  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await dialog.getByRole("button", { name: "1개 삭제" }).click();
  await expect(page).toHaveURL(/\/kubernetes$/);
  await expect(page.getByText("클러스터가 없습니다")).toBeVisible();
});

test("a stuck upgrade still locks the worker count", async ({ page }) => {
  await serve(page, [cluster("prod", { status: "Error", version: "v1.37.0", workerCountChange: "none" })]);
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("업그레이드하지 못했습니다")).toBeVisible();
  await expect(page.getByRole("button", { name: "워커 수 변경" })).toBeDisabled();
});

test("an upgrade without room says so, and goes on with fewer workers", async ({ page }) => {
  const waiting = { ...worker("prod-c", "Creating", "v1.37.0"), reason: "NO_CAPACITY" };
  const state = await serve(page, [
    cluster("prod", { status: "Upgrading", version: "v1.37.0", workerCountChange: "fewer", workers: [worker("prod-a"), worker("prod-b"), waiting] }),
  ]);
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("실행할 자리가 없음")).toBeVisible();
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("새 워커를 띄울 자리가 없습니다")).toBeVisible();
  await expect(page.getByText("실행할 자리가 없음")).toBeVisible();
  await shot(page, "no-room");
  await page.getByRole("button", { name: "워커 수 변경" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("spinbutton").fill("3");
  await expect(dialog.getByText("줄이기만 할 수 있습니다")).toBeVisible();
  await expect(dialog.getByRole("button", { name: "변경" })).toBeDisabled();
  await dialog.getByRole("spinbutton").fill("1");
  await dialog.getByRole("button", { name: "변경" }).click();
  await expect.poll(() => state.calls).toEqual([{ call: "PUT kubernetes-clusters/k8s-prod/worker-count", body: { workerCount: 1 } }]);
});

test("workers of a cluster that does not answer are not called ready", async ({ page }) => {
  await serve(page, [cluster("prod", { status: "Error" })]);
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("확인 안 됨")).toHaveCount(2);
  await expect(page.getByText("준비됨")).toHaveCount(0);
});

test("the page says why there are no workers yet", async ({ page }) => {
  const prod = cluster("prod", { workers: [], workersWait: "IMAGE" });
  await serve(page, [prod]);
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("워커에 쓸 이미지를 받는 중입니다")).toBeVisible();
  prod.workersWait = "IMAGE_FAILED";
  await page.reload();
  await expect(page.getByText("워커에 쓸 이미지를 받지 못하고 있습니다")).toBeVisible();
  await shot(page, "k8s-image-failed");
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("워커에 쓸 이미지를 받지 못하고 있습니다")).toBeVisible();
});

test("the page says what to do when the only worker is broken", async ({ page }) => {
  const broken = { ...worker("prod-a", "NotReady"), reason: "ALONE" };
  const prod = cluster("prod", { workerCount: 1, workers: [broken] });
  const state = await serve(page, [prod]);
  await page.goto("/projects/p/kubernetes/k8s-prod");
  const notice = page.getByText("워커 수를 2로 늘리면 새 워커가 준비되고 10분 뒤에 이 워커가 교체됩니다. 그 뒤 1로 줄일 수 있습니다.");
  await expect(notice).toBeVisible();
  await shot(page, "worker-alone");
  // Not while the count cannot change, nor for one that may come back.
  for (const other of [cluster("prod", { ...prod, workerCountChange: "none" }), cluster("prod", { ...prod, workers: [worker("prod-a", "NotReady")] })]) {
    state.clusters = [other];
    await page.reload();
    await expect(page.getByText("준비 안 됨", { exact: true })).toBeVisible();
    await expect(notice).toBeHidden();
  }
});

test("a full cluster says so", async ({ page }) => {
  const prod = cluster("prod", { storage: "HIGH" });
  await serve(page, [prod]);
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("클러스터 저장 공간이 거의 찼습니다")).toBeVisible();
  prod.storage = "FULL";
  await page.reload();
  await expect(page.getByText("쓰지 않는 ConfigMap, Secret부터 지우세요.")).toBeVisible();
  await shot(page, "k8s-full");
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("클러스터 저장 공간이 가득 찼습니다")).toBeVisible();
});

test("an admin is told of certificates that nobody renews", async ({ page }) => {
  await page.clock.setFixedTime(new Date("2036-06-01T00:00:00Z"));
  const prod = cluster("prod", { certificates: { renewBy: "2036-12-20T03:00:00Z" } });
  const state = await serve(page, [prod]);
  state.role = "admin";
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("클러스터 인증서를 2036. 12. 20.까지 갱신해야 합니다")).toBeVisible();
  await expect(page.getByText("갱신하지 않으면 클러스터가 멈추거나 워커가 모두 떨어집니다.")).toBeVisible();
  await shot(page, "k8s-certificates");
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("클러스터 인증서를 2036. 12. 20.까지 갱신해야 합니다")).toBeVisible();
  await shot(page, "k8s-certificates-list");
  prod.certificates = { renewBy: null };
  await page.goto("/projects/p/kubernetes/k8s-prod");
  await expect(page.getByText("클러스터 인증서를 언제까지 갱신해야 하는지 확인하지 못했습니다")).toBeVisible();
  await expect(page.getByText("갱신하지 않으면 클러스터가 멈추거나 워커가 모두 떨어집니다.")).toHaveCount(0);
  prod.certificates = { renewBy: "2036-05-20T03:00:00Z" };
  await page.reload();
  await expect(page.getByText("클러스터 인증서를 갱신할 날이 지났습니다(2036. 05. 20.)")).toBeVisible();
});

test("clusters stay to be seen where no more can be made", async ({ page }) => {
  await serve(page, [cluster("prod")], { kubernetes: false, kubernetesVersions: [] });
  await page.goto("/projects/p");
  await menu(page).getByRole("link", { name: "클러스터" }).click();
  await expect(page.getByRole("link", { name: "prod", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "클러스터 만들기" })).toBeDisabled();
});

test("without support there is no menu", async ({ page }) => {
  await serve(page, [], { kubernetes: false, kubernetesVersions: [] });
  await page.goto("/projects/p");
  await expect(menu(page).getByRole("link", { name: "VPC" })).toBeVisible();
  await expect(menu(page).getByText("쿠버네티스")).toHaveCount(0);
  await page.goto("/projects/p/kubernetes");
  await expect(page.getByText("여기서는 쿠버네티스 클러스터를 만들 수 없습니다")).toBeVisible();
  await expect(page.getByRole("button", { name: "클러스터 만들기" })).toBeDisabled();
});
