import { expect, test } from "@playwright/test";

// Screens with every list of the API failing: a list that did not load must not look like an empty one.

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
    }
    if (path === "/auth/me") {
      return route.fulfill({ json: { data: { id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false } } });
    }
    if (path === "/projects") {
      return route.fulfill({ json: { data: [{ id: "platform", name: "Platform" }] } });
    }
    // A code without a text of its own.
    return route.fulfill({ status: 500, json: { error: { code: "MACHINE_TYPES_UNAVAILABLE", message: "failed to list machine types" } } });
  });
});

const failure = "불러오지 못했습니다. 잠시 뒤 다시 시도하세요";

for (const [name, path, wrong] of [
  ["the dashboard", "/projects/platform", "문제가 있는 자원이 없습니다"],
  ["VM creation", "/projects/platform/vms/new", "사용할 수 있는 이미지가 없습니다"],
  ["project images", "/projects/platform/images", "이 프로젝트에 등록한 이미지가 없습니다"],
  ["load balancer creation", "/projects/platform/load-balancers/new", "이 VPC에 가상 머신이나 컨테이너가 없습니다"],
  ["public images", "/admin/images", "공용 이미지가 없습니다"],
  ["machine types", "/admin/machine-types", "머신 타입이 없습니다"],
]) {
  test(`${name} says the lists did not load`, async ({ page }) => {
    await page.goto(path);
    // Queries are tried again before they fail.
    await expect(page.getByRole("alert").filter({ hasText: failure }).first()).toBeVisible({ timeout: 20_000 });
    await expect(page.getByText(wrong)).toHaveCount(0);
  });
}

test("the dashboard shows no numbers for lists that did not load", async ({ page }) => {
  await page.goto("/projects/platform");
  await expect(page.getByRole("alert").first()).toBeVisible({ timeout: 20_000 });
  await expect(page.locator(".stat-value").first()).toHaveText("—");
  await expect(page.locator(".usage-value")).toHaveText(["—", "—", "—", "—", "—"]);
});

test("a VPC does not call what did not load empty", async ({ page }) => {
  await page.route("**/api/v1/projects/platform/networks", (route) =>
    route.fulfill({ json: { data: [{ id: "one", projectId: "platform", name: "one", cidr: "10.1.0.0/16", status: "Ready", createdAt: "2026-12-26T00:00:00Z" }] } }),
  );
  await page.goto("/projects/platform/vpcs/one");
  await expect(page.getByRole("alert").filter({ hasText: failure })).toBeVisible({ timeout: 20_000 });
  await expect(page.getByText("서브넷이 없습니다")).toHaveCount(0);
  await expect(page.getByText("연결된 가상 머신이 없습니다")).toHaveCount(0);
  await page.goto("/projects/platform/vpcs");
  await expect(page.getByRole("row", { name: /one/ }).getByRole("cell", { name: "—" })).toHaveCount(2, { timeout: 20_000 });
});

test("machine types stay in sight when only a refresh fails", async ({ page }) => {
  let asked = 0;
  await page.route("**/api/v1/admin/machine-types", (route) =>
    route.request().method() === "GET" && asked++ === 0
      ? route.fulfill({ json: { data: [{ id: "small", name: "Small", cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 31, enabled: true, vmCount: 0 }] } })
      : route.fulfill({ status: 500, json: { error: { code: "MACHINE_TYPES_UNAVAILABLE", message: "failed" } } }),
  );
  await page.goto("/admin/machine-types");
  const row = page.getByRole("row", { name: /Small/ });
  await expect(row).toBeVisible();
  // Saving fails, and so does the refresh after it.
  await row.locator(".switch").click();
  await expect(page.getByRole("alert").filter({ hasText: failure }).first()).toBeVisible({ timeout: 20_000 });
  await expect(row).toBeVisible();
});

const createdAt = "2026-12-26T00:00:00Z";
const volume = { id: "v1", projectId: "platform", name: "disk-one", sizeBytes: 2 ** 30, status: "Available", createdAt };
const snapshot = { id: "s1", projectId: "platform", name: "snap-one", source: "volume", volumeId: "v1", volumeName: "disk-one", sizeBytes: 2 ** 30, status: "Ready", createdAt };

test("a snapshot whose volume list did not load does not call the volume deleted", async ({ page }) => {
  await page.route("**/api/v1/health", (route) => route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true } }));
  await page.route("**/api/v1/projects/platform/snapshots/s1", (route) => route.fulfill({ json: { data: snapshot } }));
  await page.route("**/api/v1/projects/platform/snapshots", (route) => route.fulfill({ json: { data: [snapshot] } }));
  await page.goto("/projects/platform/snapshots/s1");
  await expect(page.getByRole("alert").filter({ hasText: failure })).toBeVisible({ timeout: 20_000 });
  await expect(page.getByText("disk-one", { exact: true })).toBeVisible();
  await expect(page.getByText("삭제됨")).toHaveCount(0);
  await expect(page.getByText("아직 없습니다")).toHaveCount(0);
  await expect(page.getByRole("button", { name: /되돌리기/ })).toBeDisabled();
  await page.goto("/projects/platform/snapshots");
  await expect(page.getByRole("row", { name: /snap-one/ })).toContainText("disk-one");
  await expect(page.getByText("삭제됨")).toHaveCount(0);
});

test("deleting a volume says that its snapshots are not known", async ({ page }) => {
  await page.route("**/api/v1/health", (route) => route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true } }));
  await page.route("**/api/v1/projects/platform/volumes/v1", (route) => route.fulfill({ json: { data: volume } }));
  await page.route("**/api/v1/projects/platform/volumes", (route) => route.fulfill({ json: { data: [volume] } }));
  await page.goto("/projects/platform/volumes/v1");
  await expect(page.getByRole("alert").filter({ hasText: failure })).toBeVisible({ timeout: 20_000 });
  await expect(page.getByRole("heading", { name: "스냅샷", exact: true })).toBeVisible();
  await page.getByRole("button", { name: "삭제" }).click();
  await expect(page.getByRole("dialog")).toContainText("스냅샷 목록을 불러오지 못했습니다");
  await page.goto("/projects/platform/volumes");
  await page.getByRole("checkbox", { name: /disk-one/ }).check();
  await page.getByRole("button", { name: "삭제" }).click();
  await expect(page.getByRole("dialog")).toContainText("스냅샷 목록을 불러오지 못했습니다");
});

for (const [name, path, url, row] of [
  ["volumes", "/projects/platform/volumes", "**/api/v1/projects/platform/volumes", volume],
  ["users", "/admin/users", "**/api/v1/admin/users", { id: "minji", displayName: "disk-one", role: "user", disabled: false, projects: [], createdAt }],
] as const) {
  test(`${name} stay in sight when only a refresh fails`, async ({ page }) => {
    let broken = false;
    await page.route(url, (route) =>
      broken ? route.fulfill({ status: 500, json: { error: { code: "X_UNAVAILABLE", message: "failed" } } }) : route.fulfill({ json: { data: [row] } }),
    );
    await page.goto(path);
    await expect(page.getByRole("row", { name: /disk-one/ })).toBeVisible();
    broken = true;
    // Coming back to the window loads the list again.
    await expect(async () => {
      await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
      await expect(page.getByRole("alert").filter({ hasText: "최신 상태를 불러오지 못했습니다" })).toBeVisible({ timeout: 3_000 });
    }).toPass({ timeout: 40_000 });
    await expect(page.getByRole("row", { name: /disk-one/ })).toBeVisible();
    await expect(page.getByRole("alert")).toHaveCount(1);
  });
}
