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
  ["the dashboard", "/projects/platform", "문제가 있는 리소스가 없습니다"],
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
