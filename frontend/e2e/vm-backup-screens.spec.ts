import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The VM backup screens with the API answered here: backing up a stopped VM, what a waiting backup blocks, making a VM
// from a VM's backup, and a VM being made from one. That a backup really copies every disk of a VM is tested by
// backend/e2e.
const GiB = 1024 ** 3;
const at = "2026-12-28T05:20:00Z";

type VMRow = Record<string, unknown> & { id: string };

async function serve(page: Page, options: { vms?: VMRow[]; waiting?: boolean } = {}) {
  const vm = (id: string, name: string, extra: Record<string, unknown> = {}): VMRow => ({
    id, projectId: "p", name, imageId: "p-ubuntu", machineTypeId: "medium", subnetId: "s-app", status: "Stopped", createdAt: at,
    cpu: 2, memoryBytes: 4 * GiB, rootDiskBytes: 20 * GiB, osType: "linux", firmware: "bios", installIsoAttached: false, ...extra,
  });
  const state = {
    calls: [] as string[],
    bodies: [] as unknown[],
    vms: options.vms ?? [vm("p-db", "db"), vm("p-web", "web", { status: "Running" })],
    backups: [
      { id: "b-vm", projectId: "p", name: "before-upgrade", kind: "vm", sourceId: "p-gone", sourceName: "old-db", sizeBytes: 70 * GiB, storedBytes: 6 * GiB,
        status: "Ready", storeState: "present", createdAt: at, startedAt: at, finishedAt: "2026-12-28T06:52:00Z",
        parts: [{ kind: "rootdisk", name: "old-db", sizeBytes: 20 * GiB }, { kind: "volume", volumeId: "p-pg", name: "pgdata", sizeBytes: 50 * GiB }],
        vm: { imageId: "p-ubuntu", machineTypeId: "medium", cpu: 2, memoryBytes: 4 * GiB, rootDiskBytes: 20 * GiB, subnetId: "s-db", osType: "linux", firmware: "bios" } },
      { id: "b-vol", projectId: "p", name: "logs-1219", kind: "volume", sourceId: "p-logs", sourceName: "logs", sizeBytes: 20 * GiB, status: "Ready", storeState: "present", createdAt: at },
      ...(options.waiting
        ? [{ id: "b-wait", projectId: "p", name: "db-0601", kind: "vm", sourceId: "p-db", sourceName: "db", sizeBytes: 30 * GiB, status: "Queued", createdAt: at }]
        : []),
    ] as Array<Record<string, unknown>>,
  };
  const volumes = [
    { id: "p-data", projectId: "p", name: "data", sizeBytes: 10 * GiB, status: "InUse", vmId: "p-db", createdAt: at },
    { id: "p-logs", projectId: "p", name: "logs", sizeBytes: 20 * GiB, status: "Available", createdAt: at },
  ];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, code = 200) => route.fulfill({ status: code, json: { data } });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}`);
      state.bodies.push(request.postDataJSON());
      if (method === "POST" && path === "backups/b-vm/vms") {
        const made = vm("p-new", "db-back", { sourceBackupId: "b-vm", restoreState: "Queued", status: "Provisioning" });
        state.vms.push(made);
        return reply(made, 201);
      }
      if (method === "POST" && path === "backups") {
        return reply({ ...state.backups[0], id: "b-new", status: "Queued" }, 201);
      }
      if (path.endsWith("/restore/cancel")) {
        return route.fulfill({ status: 202 });
      }
      if (path.endsWith("/restore/accept")) {
        return reply(state.vms[0]);
      }
      return route.fulfill({ status: 202 });
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, backups: true } });
    }
    if (path === "/auth/me") {
      return reply({ id: "minji", displayName: "김민지", role: "user", mustChangePassword: false });
    }
    if (path === "/projects") {
      return reply([{ id: "p", name: "Platform" }]);
    }
    if (path === "/machine-types") {
      return reply([{ id: "medium", name: "m1.medium", cpu: 2, memoryBytes: 4 * GiB, rootDiskBytes: 20 * GiB, enabled: true }]);
    }
    if (path === "networks") {
      return reply([{ id: "n-prod", projectId: "p", name: "prod", cidr: "10.0.0.0/16", status: "Ready", createdAt: at }]);
    }
    if (path === "networks/n-prod/subnets") {
      return reply([
        { id: "s-app", networkId: "n-prod", projectId: "p", name: "app", cidr: "10.0.1.0/24", gateway: "10.0.1.1", type: "private", status: "Ready", createdAt: at },
        { id: "s-db", networkId: "n-prod", projectId: "p", name: "db", cidr: "10.0.2.0/24", gateway: "10.0.2.1", type: "private", status: "Ready", createdAt: at },
      ]);
    }
    if (path === "backups") {
      return route.fulfill({ json: { data: state.backups, store: { known: true, storage: "other" } } });
    }
    if (path.startsWith("backups/")) {
      const backup = state.backups.find((b) => b.id === path.split("/")[1]);
      return route.fulfill({ json: { data: backup, volumes: [] } });
    }
    if (path === "volumes") {
      return reply(volumes);
    }
    if (path.endsWith("/backup-estimate")) {
      return reply({ seconds: 3720 });
    }
    if (path === "vms") {
      return reply(state.vms);
    }
    if (path === "images") {
      const image = (id: string, name: string, extra: Record<string, unknown>) => ({ id, projectId: "p", name, osType: "linux", sourceUrl: "", status: "Ready",
        createdAt: at, scope: "project", sourceKind: "url", ...extra });
      return reply([image("p-ubuntu", "ubuntu", { vmBackups: 0 }), image("p-old", "old-db-image", { vmBackups: 2 }), image("p-spare", "spare", { vmBackups: 0 })]);
    }
    if (path.startsWith("vms/") && path.split("/").length === 2) {
      const found = state.vms.find((v) => v.id === path.split("/")[1]);
      return reply({ virtualMachine: found, runtimeStatus: found?.restoreState ? "Stopped" : found?.status, failureReason: "", failureMessage: "", vmiPhase: "",
        vmiIp: "", nodeName: "", dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [] });
    }
    return reply([]);
  });
  return state;
}

test("a stopped VM is backed up with its volumes, after being told it cannot start meanwhile", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/vms/p-db");
  await page.getByRole("button", { name: "백업 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("db · 루트 디스크 20 GiB + 볼륨 1개")).toBeVisible();
  await expect(dialog.getByText("약 1시간 2분 걸립니다. 그동안 이 가상 머신을 시작할 수 없습니다.")).toBeVisible();
  await dialog.getByLabel("이름").fill("db-before");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST backups"]);
  expect(state.bodies[0]).toEqual({ name: "db-before", vmId: "p-db" });
});

test("a running VM is not backed up, and the list offers only stopped ones", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/vms/p-web");
  const backup = page.getByRole("button", { name: "백업 만들기" });
  await expect(backup).toBeDisabled();
  await expect(backup).toHaveAttribute("title", "가상 머신을 중지하세요");

  await page.goto("/projects/p/backups");
  await page.getByRole("button", { name: "백업 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("radiogroup", { name: "원본" }).getByText("가상 머신", { exact: true }).click();
  await expect(dialog.getByRole("combobox", { name: "가상 머신" }).locator("option")).toHaveText(["db · 루트 디스크 20 GiB + 볼륨 1개"]);
});

test("a VM whose backup waits cannot start, and the way to cancel it is at hand", async ({ page }) => {
  await serve(page, { waiting: true });
  await page.goto("/projects/p/vms/p-db");
  const start = page.getByRole("button", { name: "시작", exact: true });
  await expect(start).toBeDisabled();
  await expect(start).toHaveAttribute("title", "백업 db-0601이(가) 끝날 때까지 시작할 수 없습니다");
  await expect(page.getByRole("button", { name: "백업 만들기" })).toBeDisabled();
  await page.getByRole("link", { name: "백업 취소" }).click();
  await expect(page).toHaveURL(/\/projects\/p\/backups\/b-wait$/);
});

test("the list tells VM backups from volume ones", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/backups");
  const row = (name: string) => page.getByRole("row").filter({ has: page.getByRole("link", { name, exact: true }) });
  await expect(row("before-upgrade")).toContainText("가상 머신 old-db (삭제됨)");
  await page.getByRole("radiogroup", { name: "원본" }).getByText("가상 머신", { exact: true }).click();
  await expect(row("before-upgrade")).toBeVisible();
  await expect(row("logs-1219")).toHaveCount(0);
});

test("a VM is made from a VM's backup with new disks, in a subnet picked", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/backups/b-vm");
  await expect(page.getByText("m1.medium (백업할 때)")).toBeVisible();
  await expect(page.getByText("루트 디스크 20 GiB · 볼륨 pgdata 50 GiB")).toBeVisible();
  await page.getByRole("button", { name: "이 백업으로 가상 머신 만들기" }).click();
  const dialog = page.getByRole("dialog");
  // The subnet the VM had is offered first.
  await expect(dialog.getByLabel("서브넷")).toHaveValue("s-db");
  await expect(dialog.getByText("새로 만듦")).toHaveCount(2);
  // What logs in to it is what was on its disks when it was backed up.
  await expect(dialog.getByText("비밀번호와 SSH 키가 백업할 때의 것으로 돌아갑니다")).toBeVisible();
  await dialog.getByLabel("이름").fill("db-back");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST backups/b-vm/vms"]);
  expect(state.bodies[0]).toEqual({ name: "db-back", subnetId: "s-db" });
  await expect(page).toHaveURL(/\/projects\/p\/vms\/p-new$/);
});

test("a VM being filled from a backup cannot start or be deleted, only cancelled", async ({ page }) => {
  const state = await serve(page, {
    vms: [{ id: "p-new", projectId: "p", name: "db-back", imageId: "p-ubuntu", machineTypeId: "medium", status: "Provisioning", createdAt: at, cpu: 2,
      memoryBytes: 4 * GiB, rootDiskBytes: 20 * GiB, osType: "linux", firmware: "bios", installIsoAttached: false, sourceBackupId: "b-vm", restoreState: "Running" }],
  });
  await page.goto("/projects/p/vms/p-new");
  await expect(page.getByText("백업으로 디스크를 채우는 중입니다")).toBeVisible();
  await expect(page.getByRole("button", { name: "시작", exact: true })).toBeDisabled();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
  await page.getByRole("button", { name: "복원 취소" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("취소한 가상 머신은 삭제할 수 있습니다.")).toBeVisible();
  await dialog.getByRole("button", { name: "복원 취소" }).click();
  await expect.poll(() => state.calls).toEqual(["POST vms/p-new/restore/cancel"]);

  await page.goto("/projects/p/vms");
  await expect(page.getByRole("row").filter({ hasText: "db-back" })).toContainText("복원 중");
});

test("a held VM is kept as it is, or deleted", async ({ page }) => {
  const state = await serve(page, {
    vms: [{ id: "p-held", projectId: "p", name: "db-held", imageId: "p-ubuntu", machineTypeId: "medium", status: "Stopped", createdAt: at, cpu: 2,
      memoryBytes: 4 * GiB, rootDiskBytes: 20 * GiB, osType: "linux", firmware: "bios", installIsoAttached: false, sourceBackupId: "b-vm", restoreState: "Held",
      restoreError: "the virtual machine was found running before its disks were filled" }],
  });
  await page.goto("/projects/p/vms/p-held");
  await expect(page.getByText("the virtual machine was found running before its disks were filled")).toBeVisible();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await page.getByRole("button", { name: "그대로 쓰기" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "그대로 쓰기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST vms/p-held/restore/accept"]);
});

test("deleting an image that VM backups were made with says they can no longer be restored", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/images");
  await page.getByRole("checkbox", { name: /spare/ }).check();
  await page.getByRole("button", { name: "삭제" }).click();
  await expect(page.getByRole("dialog").getByText(/더 이상 가상 머신으로 되살릴 수 없습니다/)).toHaveCount(0);
  await page.getByRole("dialog").getByRole("button", { name: "취소" }).click();
  await page.getByRole("checkbox", { name: /old-db-image/ }).check();
  await page.getByRole("button", { name: "삭제" }).click();
  await expect(page.getByRole("dialog").getByText("이 이미지로 만든 가상 머신 백업 2개는 더 이상 가상 머신으로 되살릴 수 없습니다.")).toBeVisible();
});
