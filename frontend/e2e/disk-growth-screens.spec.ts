import { expect, test, type Page } from "@playwright/test";
import { shot } from "./shot";

// A volume and a VM's root disk grow from their pages, only where the cluster's storage lets disks grow.

const createdAt = "2026-12-27T00:00:00Z";
const GIB = 2 ** 30;

type Mock = {
  growth: boolean;
  volume?: Record<string, unknown>;
  vm?: Record<string, unknown>;
  asked: unknown[];
  diskBytes?: number;
  backups?: Record<string, unknown>[];
};

async function mock(page: Page, m: Mock) {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const ok = (data: unknown, status = 200) => route.fulfill({ status, json: { data } });
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (route.request().method() === "POST") {
      m.asked.push([path, route.request().postDataJSON()]);
      if (m.diskBytes) {
        return route.fulfill({ status: 409, json: { error: { code: "VOLUME_DISK_LARGER", message: "already", diskBytes: m.diskBytes } } });
      }
      return ok(path.endsWith("/grow") ? { ...m.volume, sizeBytes: 40 * GIB } : { ...(m.vm?.virtualMachine as object), rootDiskBytes: 40 * GIB }, 202);
    }
    switch (path) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, volumeGrowth: m.growth, backups: Boolean(m.backups) } });
      case "/projects/p/backups":
        return route.fulfill({ json: { data: m.backups ?? [], store: { known: true } } });
      case "/auth/me":
        return ok({ id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false });
      case "/projects":
        return ok([{ id: "p", name: "P", description: "", createdAt }]);
      case "/projects/p/volumes/d":
        return ok(m.volume);
      case "/projects/p/volumes":
        return ok(m.volume ? [m.volume] : []);
      case "/projects/p/vms/x":
        return ok(m.vm);
    }
    return ok([]);
  });
}

const volume = { id: "d", projectId: "p", name: "data-1", status: "Available", sizeBytes: 20 * GIB, createdAt };
const vm = {
  virtualMachine: { id: "x", projectId: "p", name: "web", createdAt, status: "Running", cpu: 1, memoryBytes: GIB, rootDiskBytes: 20 * GIB, imageId: "", subnetId: "", osType: "linux", firmware: "bios" },
  runtimeStatus: "Running",
  dataVolumePhase: "Succeeded",
  pvcPhase: "Bound",
  pvcCapacity: "20Gi",
  events: [],
};

test("a volume grows to a larger size", async ({ page }) => {
  const m: Mock = { growth: true, volume, asked: [] };
  await mock(page, m);
  await page.goto("/projects/p/volumes/d");
  await page.getByRole("button", { name: "크기 늘리기" }).click();
  const dialog = page.getByRole("dialog");
  const size = dialog.getByLabel("새 크기 (GiB)");
  await size.fill("20");
  await expect(dialog.getByText("20 GiB보다 커야 합니다. 최대 1024 GiB")).toBeVisible();
  await expect(dialog.getByRole("button", { name: "늘리기" })).toBeDisabled();
  await size.fill("40");
  await expect(dialog.getByText(/resize2fs/)).toBeVisible();
  await shot(page, "volume-grow");
  await dialog.getByRole("button", { name: "늘리기" }).click();
  await expect(dialog).toHaveCount(0);
  expect(m.asked).toEqual([["/projects/p/volumes/d/grow", { sizeGiB: 40 }]]);
});

test("a volume cannot grow where the storage does not let it, and says why", async ({ page }) => {
  await mock(page, { growth: false, volume, asked: [] });
  await page.goto("/projects/p/volumes/d");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
  await expect(page.getByText("크기 늘리기: 이 클러스터의 저장소는 크기를 늘릴 수 없습니다")).toBeVisible();
});

test("a growing volume says so, with what holds it up", async ({ page }) => {
  await mock(page, { growth: true, volume: { ...volume, status: "InUse", vmId: "x", growing: true, growMessage: "no space left" }, asked: [] });
  await page.goto("/projects/p/volumes/d");
  await expect(page.getByText("늘리는 중", { exact: true })).toBeVisible();
  await expect(page.getByText("no space left")).toBeVisible();
  await shot(page, "volume-growing");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
});

test("a VM's root disk grows from its disks", async ({ page }) => {
  const m: Mock = { growth: true, vm, asked: [] };
  await mock(page, m);
  await page.goto("/projects/p/vms/x/volumes");
  await page.getByRole("button", { name: "크기 늘리기" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText(/다시 시작하면/)).toBeVisible();
  await dialog.getByLabel("새 크기 (GiB)").fill("40");
  await dialog.getByRole("button", { name: "늘리기" }).click();
  await expect(dialog).toHaveCount(0);
  expect(m.asked).toEqual([["/projects/p/vms/x/grow-root-disk", { sizeGiB: 40 }]]);
});

test("a growing root disk shows both sizes", async ({ page }) => {
  await mock(page, { growth: true, vm: { ...vm, virtualMachine: { ...vm.virtualMachine, rootDiskBytes: 40 * GIB }, rootDiskGrowing: true }, asked: [] });
  await page.goto("/projects/p/vms/x/volumes");
  await expect(page.getByText("20 GiB → 40 GiB")).toBeVisible();
  await shot(page, "root-disk-growing");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
});

test("a disk larger than the database says is not grown, and says how large it is", async ({ page }) => {
  await mock(page, { growth: true, volume, asked: [], diskBytes: 50 * GIB });
  await page.goto("/projects/p/volumes/d");
  await page.getByRole("button", { name: "크기 늘리기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("새 크기 (GiB)").fill("40");
  await dialog.getByRole("button", { name: "늘리기" }).click();
  await expect(dialog.getByText("디스크가 이미 50 GiB입니다. 그보다 크게 입력하세요")).toBeVisible();
});

test("a volume whose state the cluster did not give in time says so, on the list and its page", async ({ page }) => {
  await mock(page, { growth: true, volume: { ...volume, status: "InUse", vmId: "x", stateUnread: true }, asked: [] });
  for (const path of ["/projects/p/volumes", "/projects/p/volumes/d"]) {
    await page.goto(path);
    await expect(page.getByText("최신 상태를 불러오지 못했습니다")).toBeVisible();
  }
  await mock(page, { growth: true, volume, asked: [] });
  await page.goto("/projects/p/volumes/d");
  await expect(page.getByRole("heading", { name: "data-1" })).toBeVisible();
  await expect(page.getByText("최신 상태를 불러오지 못했습니다")).toHaveCount(0);
});

// A disk a backup is to read, or one being filled from a backup, does not grow: the copy would not be the size recorded.
test("a disk does not grow while a backup reads it, and says which", async ({ page }) => {
  const backups = [{ id: "b", projectId: "p", name: "nightly", kind: "vm", sourceId: "x", status: "Running", createdAt }];
  await mock(page, { growth: true, volume: { ...volume, status: "InUse", vmId: "x" }, vm, backups, asked: [] });
  await page.goto("/projects/p/volumes/d");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
  await expect(page.getByText("크기 늘리기: 백업 nightly이(가) 끝날 때까지 늘릴 수 없습니다")).toBeVisible();
  await page.goto("/projects/p/vms/x/volumes");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toHaveAttribute("title", "백업 nightly이(가) 끝날 때까지 늘릴 수 없습니다");
});

test("a disk being filled from a backup does not grow", async ({ page }) => {
  await mock(page, { growth: true, volume: { ...volume, status: "Restoring", restoreState: "Running" }, asked: [] });
  await page.goto("/projects/p/volumes/d");
  await expect(page.getByRole("button", { name: "크기 늘리기" })).toBeDisabled();
  await expect(page.getByText("크기 늘리기: 백업으로 채우는 중이거나 확인이 필요해 늘릴 수 없습니다")).toBeVisible();
});
