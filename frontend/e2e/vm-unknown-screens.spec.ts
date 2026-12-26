import { expect, test } from "@playwright/test";

// VMs of a cluster that did not answer in time, with the API answered here.
test("a VM whose status could not be read is called neither running nor being made", async ({ page }) => {
  const vm = (name: string, status: string) => ({ id: `p-${name}`, projectId: "p", name, imageId: "i", machineTypeId: "small", subnetId: "", status,
    createdAt: "2026-12-26T05:20:00Z", cpu: 2, memoryBytes: 4 * 1024 ** 3, rootDiskBytes: 40 * 1024 ** 3 });
  let vms = [vm("web", "Unknown"), vm("db", "Running")];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
    }
    const answers: Record<string, unknown> = {
      "/auth/me": { id: "minji", displayName: "김민지", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "Platform" }],
      "/projects/p/vms": vms,
    };
    return route.fulfill({ json: { data: answers[path] ?? [] } });
  });
  await page.goto("/projects/p/vms");
  const warning = page.getByText("상태를 확인하지 못한 가상 머신이 있습니다");
  await expect(page.getByRole("row").filter({ hasText: "p-web" })).toContainText("확인 안 됨");
  await expect(page.getByRole("row").filter({ hasText: "p-db" })).toContainText("실행 중");
  await expect(warning).toBeVisible();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-unknown.png` });
  }
  await page.goto("/projects/p");
  await expect(warning).toBeVisible();
  await expect(page.locator(".stat-value").nth(0)).toHaveText("2");
  await expect(page.locator(".stat-value").nth(1)).toHaveText("—");

  vms = [vm("db", "Running")];
  await page.goto("/projects/p");
  await expect(page.locator(".stat-value").nth(1)).toHaveText("1");
  await expect(warning).toHaveCount(0);
});
