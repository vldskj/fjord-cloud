import { expect, test } from "@playwright/test";
import type { Page, Request } from "@playwright/test";

// Moving VMs between hosts in admin mode, with the API answered here.
const GiB = 1024 ** 3;
const ago = (seconds: number) => new Date(Date.now() - seconds * 1000).toISOString();
const host = (name: string, fields: object = {}) => ({
  name, status: "Ready", heardAt: ago(3), cordoned: false, memoryPressure: false, diskPressure: false, cores: 16, memoryBytes: 30 * GiB,
  os: "Rocky Linux 9.8", kubernetesVersion: "v1.37.2", load: { vms: 2, vcpus: 22, memoryBytes: 20 * GiB }, freeMemoryBytes: 21 * GiB, ...fields,
});
const vm = (id: string, fields: object = {}) => ({
  id: `platform-${id}`, name: id, projectId: "platform", projectName: "Platform", status: "Running", vcpus: 2, memoryBytes: 4 * GiB, movable: true, createdAt: "2026-12-01T00:00:00Z", ...fields,
});
const move = (id: string, fields: object = {}) => ({
  id: `move-${id}`, projectId: "platform", vmId: `platform-${id}`, vmName: id, vmCreatedAt: "2026-12-01T00:00:00Z", fromHost: "host-1", chosenHost: "", toHost: "", state: "Moving", reason: "", detail: "",
  restarts: false, requestedBy: "me", createdAt: ago(60), endedAt: null, stopping: "", ...fields,
});
const hosts = [host("host-1"), host("host-2"), host("host-3", { freeMemoryBytes: GiB }), host("control-1", { whyNoVms: "ControlPlane", freeMemoryBytes: 0 })];
const vms = [
  vm("web"), vm("db"), vm("win", { movable: false }), vm("batch", { status: "Stopping" }),
  vm("shop", { clusterId: "k1" }), vm("stray", { projectName: "", createdAt: undefined }),
];

type State = { moves: object[] | "fails"; refuse: Record<string, string>; asked: Request[]; on: boolean; hosts: object[] };

async function open(page: Page, fields: Partial<State> = {}) {
  const state: State = { moves: [], refuse: {}, asked: [], on: true, hosts, ...fields };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "");
    if (path.startsWith("/admin/moves")) {
      state.asked.push(request);
    }
    if (path.startsWith("/admin/moves/")) {
      const code = state.refuse[path.split("/").at(-1)!];
      return code ? route.fulfill({ status: 409, json: { error: { code, message: "no" } } }) : route.fulfill({ status: 202, json: { data: move("web") } });
    }
    if (path === "/admin/moves" && state.moves === "fails") {
      return route.fulfill({ status: 503, json: { error: { code: "VM_MOVES_UNAVAILABLE", message: "no" } } });
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "me", displayName: "나", role: "admin", mustChangePassword: false },
      "/projects": [{ id: "platform", name: "Platform", description: "", createdAt: ago(9999) }],
      "/admin/hosts": state.hosts,
      "/admin/hosts/host-1": { ...host("host-1"), virtualMachines: vms },
      "/admin/moves": state.moves,
    };
    return path === "/health" ? route.fulfill({ json: { status: "ok", vmMoves: state.on } }) : route.fulfill({ json: { data: all[path] ?? [] } });
  });
  await page.goto("/admin/cluster/hosts/host-1");
  await expect(page.getByRole("link", { name: "web", exact: true }).first()).toBeVisible();
  return state;
}

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
};
const pick = (page: Page, name: string) => page.getByRole("checkbox", { name: `${name} 선택` });
const begin = (page: Page) => page.getByRole("button", { name: "옮기기", exact: true }).first();
const confirm = (page: Page) => page.getByRole("dialog").getByRole("button", { name: "옮기기", exact: true });
const sent = (state: State, method: string) =>
  state.asked.filter((r) => r.method() === method).map((r) => `${decodeURIComponent(new URL(r.url()).pathname.split("/moves/")[1])} ${r.postData() ?? ""}`.trim());

test("moving is not there while it is turned off", async ({ page }) => {
  const state = await open(page, { on: false });
  await expect(page.getByRole("checkbox")).toHaveCount(0);
  await expect(page.getByText("옮기기")).toHaveCount(0);
  expect(state.asked).toHaveLength(0);
});

test("one VM is moved to a chosen host", async ({ page }) => {
  const state = await open(page);
  await expect(begin(page)).toBeDisabled();
  for (const name of ["batch", "shop", "stray"]) {
    await expect(pick(page, name)).toBeDisabled();
  }
  await pick(page, "web").check();
  await expect(page.getByText("1개 선택됨")).toBeVisible();
  await begin(page).click();
  const dialog = page.getByRole("dialog", { name: "가상 머신 옮기기: web" });
  await expect(dialog.getByRole("radio", { name: "자동" })).toBeChecked();
  await expect(dialog.getByRole("radio", { name: /host-1/ })).toHaveCount(0);
  await expect(dialog.getByRole("radio", { name: /host-3.*메모리가 모자랍니다/ })).toBeDisabled();
  await expect(dialog.getByRole("radio", { name: /control-1.*클러스터 관리용/ })).toBeDisabled();
  await expect(dialog.getByRole("radio", { name: /host-2.*할당 가능한 메모리 21 GiB/ })).toBeEnabled();
  await dialog.getByText("host-2").click();
  await shot(page, "move-one");
  state.moves = [move("web", { chosenHost: "host-2" })];
  await confirm(page).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.getByText("옮기는 중 → host-2")).toBeVisible();
  await expect(pick(page, "web")).toBeDisabled();
  await expect(pick(page, "web")).not.toBeChecked();
  expect(sent(state, "POST")).toEqual(['platform/platform-web {"host":"host-2","restart":false}']);
  expect(new URL(state.asked.find((r) => r.method() === "POST")!.url()).searchParams.get("createdAt")).toBe("2026-12-01T00:00:00Z");
});

test("several VMs are moved, and those that cannot be are said", async ({ page }) => {
  const state = await open(page, { refuse: { "platform-db": "HOST_FULL" } });
  await page.getByRole("checkbox", { name: "모두 선택" }).check();
  await expect(page.getByText("3개 선택됨")).toBeVisible();
  await begin(page).click();
  const dialog = page.getByRole("dialog", { name: "가상 머신 옮기기" });
  await expect(dialog).toContainText("옮길 것 (2)");
  await expect(dialog).toContainText("건너뛰는 것 (1)");
  await expect(dialog).toContainText("켜 둔 채 옮길 수 없는 가상 머신입니다");
  await shot(page, "move-many");
  await confirm(page).click();
  // What could not be moved stays, and is all that is asked for again.
  await expect(dialog.getByRole("alert")).toContainText("받을 호스트에 메모리가 모자랍니다");
  await expect(dialog).toContainText("옮길 것 (1)");
  await shot(page, "move-refused");
  state.refuse = {};
  await confirm(page).click();
  await expect(dialog).toHaveCount(0);
  await expect(pick(page, "db")).not.toBeChecked();
  expect(sent(state, "POST")).toEqual(['platform/platform-web {"host":"","restart":false}', 'platform/platform-db {"host":"","restart":false}', 'platform/platform-db {"host":"","restart":false}']);
});

test("there is nothing to confirm where nothing can be moved", async ({ page }) => {
  await open(page, { hosts: [hosts[0], hosts[3]] });
  await pick(page, "web").check();
  await begin(page).click();
  await expect(page.getByRole("dialog")).toContainText("가상 머신을 받을 수 있는 호스트가 없습니다");
  await expect(confirm(page)).toBeDisabled();
  await page.getByRole("dialog").getByRole("button", { name: "취소" }).click();
  await pick(page, "web").uncheck();
  await pick(page, "win").check();
  await begin(page).click();
  await expect(page.getByRole("radio", { name: /켜 둔 채 옮기기.*옮길 수 없는 가상 머신/ })).toBeDisabled();
  await expect(confirm(page)).toBeDisabled();
});

test("one that cannot be moved as it runs is turned off only when the admin says so", async ({ page }) => {
  const state = await open(page);
  await pick(page, "win").check();
  await begin(page).click();
  await expect(page.getByRole("dialog").getByRole("radio", { name: /켜 둔 채/ })).toBeDisabled();
  await expect(page.getByRole("dialog").getByRole("radio", { name: /껐다가/ })).not.toBeChecked();
  await expect(confirm(page)).toBeDisabled();
  await page.getByRole("dialog").getByText("껐다가 다른 호스트에서 켜기").click();
  await expect(page.getByRole("dialog")).toContainText("강제로 끕니다");
  await shot(page, "move-restart");
  await confirm(page).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(sent(state, "POST")).toEqual(['platform/platform-win {"host":"","restart":true}']);
});

test("a VM that is off on its way is still seen", async ({ page }) => {
  await open(page, {
    moves: [
      move("web", { restarts: true, state: "Stopping", chosenHost: "host-2" }), move("db", { restarts: true, state: "Returning", stopping: "NOT_STARTED_THERE" }),
      move("gone", { restarts: true, state: "Starting" }),
      move("old", { restarts: true, state: "Failed", reason: "NOT_STARTED_THERE", endedAt: ago(100) }),
      move("off", { restarts: true, state: "Failed", reason: "LEFT_OFF", endedAt: ago(200) }),
      move("stuck", { restarts: true, state: "Failed", reason: "NOT_ON_AGAIN", endedAt: ago(300) }),
    ],
  });
  await expect(page.getByRole("row").filter({ hasText: "끄는 중 → host-2" })).toContainText("web");
  await expect(page.getByRole("row").filter({ hasText: "원래대로 켜는 중" })).toContainText("db");
  await expect(page.getByRole("button", { name: "db 옮기기 취소" })).toHaveCount(0);
  const recent = page.getByRole("table", { name: "옮기기 기록" });
  await expect(recent.getByRole("row")).toHaveText([/가상 머신/, /gone.*껐다가 켜기.*켜는 중/, /old.*껐다가 켜기.*다른 호스트에서 켜지 못해 원래대로 켰습니다/, /off.*직접 켜야 할 수 있습니다/, /stuck.*다시 켰지만, 아직 켜지지 않았습니다/]);
  await expect(page.getByRole("button", { name: "gone 옮기기 취소" })).toBeVisible();
  await shot(page, "moves-restart");
});

test("moves that go on can be canceled, and those that ended say how", async ({ page }) => {
  const state = await open(page, {
    refuse: { "platform-db": "VM_NOT_MOVING" },
    moves: [
      move("web", { state: "Waiting" }), move("db"), move("far", { fromHost: "host-2" }),
      move("api-1", { state: "Done", toHost: "host-2", endedAt: ago(300) }),
      move("api-2", { state: "Failed", reason: "NO_ROOM", endedAt: ago(200) }),
      move("api-3", { state: "Failed", reason: "NOT_STARTED", detail: "in-flight migration detected", endedAt: ago(400) }),
      move("api-4", { state: "Canceled", reason: "CANCELED", endedAt: ago(500) }),
      move("back", { state: "Done", fromHost: "host-2", toHost: "host-1", endedAt: ago(600) }),
      move("other", { state: "Done", fromHost: "host-2", toHost: "host-3", endedAt: ago(100) }),
    ],
  });
  await expect(page.getByText("기다리는 중")).toBeVisible();
  const recent = page.getByRole("table", { name: "옮기기 기록" });
  await expect(recent.getByRole("row")).toHaveText([/가상 머신/, /api-2.*옮기지 못함.*받을 호스트에 자리가 없습니다/, /api-1.*host-2.*옮김/, /api-3.*제때 시작하지 못했습니다.*in-flight/, /api-4.*취소됨/, /back.*host-2host-1/]);
  await shot(page, "moves");
  await page.getByRole("button", { name: "db 옮기기 취소" }).click();
  await expect(page.getByRole("alert")).toContainText("옮기는 중인 가상 머신이 아닙니다");
  state.moves = [move("web", { stopping: "CANCELED" })];
  await page.getByRole("button", { name: "web 옮기기 취소" }).click();
  await expect(page.getByText("취소하는 중")).toBeVisible();
  await expect(page.getByRole("button", { name: "web 옮기기 취소" })).toHaveCount(0);
  expect(sent(state, "DELETE")).toEqual(["platform/platform-db", "platform/platform-web"]);
  // A VM made anew with the same ID is not the one that was seen.
  expect(state.asked.filter((r) => r.method() === "DELETE").map((r) => new URL(r.url()).searchParams.get("createdAt"))).toEqual(["2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z"]);
});

test("moves that did not load are not shown as none", async ({ page }) => {
  await open(page, { moves: "fails" });
  await expect(page.getByRole("alert")).toContainText("옮기기 기록을 읽지 못했습니다", { timeout: 60_000 });
  await expect(page.getByRole("row").filter({ hasText: "web" })).toContainText("확인 안 됨");
});

for (const moving of [true, false]) {
  test(`the user of a VM ${moving ? "reads that it is being moved" : "reads nothing of a move otherwise"}`, async ({ page }) => {
    await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
    const virtualMachine = { id: "web", projectId: "platform", name: "web", imageId: "i", status: "Stopping", cpu: 1, memoryBytes: GiB, rootDiskBytes: GiB, subnetId: "", createdAt: ago(9999) };
    const all: Record<string, unknown> = {
      "/auth/me": { id: "me", displayName: "나", role: "user", mustChangePassword: false },
      "/projects": [{ id: "platform", name: "Platform", description: "", createdAt: ago(9999) }],
      "/projects/platform/vms/web": { virtualMachine, runtimeStatus: "Stopping", events: [], securityGroups: [], ...(moving ? { moving } : {}) },
    };
    await page.route("**/api/v1/**", (route) => {
      const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
      return path === "/health" ? route.fulfill({ json: { status: "ok", vmMoves: true } }) : route.fulfill({ json: { data: all[path] ?? [] } });
    });
    await page.goto("/projects/platform/vms/web");
    await expect(page.getByRole("heading", { name: "네트워크" })).toBeVisible();
    await expect(page.getByText("관리자가 가상 머신을 다른 호스트로 옮기는 중입니다")).toHaveCount(moving ? 1 : 0);
  });
}
