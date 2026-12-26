import { expect, test } from "@playwright/test";

// A detail page keeps what it shows when only loading it again fails, and gives it up when it is gone.

const createdAt = "2026-12-26T00:00:00Z";
const own = { id: "x", projectId: "p", name: "thing-one", createdAt, status: "Ready" };
const size = { cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 30 };
const pages: Array<[string, string, string, unknown]> = [
  ["VM", "/projects/p/vms/x", "/projects/p/vms/x", { virtualMachine: { ...own, ...size, imageId: "", subnetId: "", osType: "linux", firmware: "bios" }, runtimeStatus: "Running", events: [] }],
  ["volume", "/projects/p/volumes/x", "/projects/p/volumes/x", { ...own, status: "Available", sizeBytes: 2 ** 30 }],
  ["snapshot", "/projects/p/snapshots/x", "/projects/p/snapshots/x", { ...own, source: "volume", volumeId: "v", volumeName: "v", sizeBytes: 2 ** 30 }],
  ["security group", "/projects/p/security-groups/x", "/projects/p/security-groups/x", { ...own, networkId: "n", rules: [], vms: [], containers: [] }],
  ["project", "/admin/projects/x", "/admin/projects/x", { ...own, description: "", memberCount: 0, cpuMillis: 0, memoryBytes: 0, diskBytes: 0 }],
];

for (const [name, path, call, thing] of pages) {
  test(`the page of a ${name} stays when a refresh fails`, async ({ page }) => {
    let status = 200;
    let asked = 0;
    await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
    await page.route("**/api/v1/**", (route) => {
      const ok = (data: unknown) => route.fulfill({ json: { data } });
      switch (new URL(route.request().url()).pathname.replace("/api/v1", "")) {
        case "/health":
          return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true } });
        case "/auth/me":
          return ok({ id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false });
        case "/projects":
          return ok([{ id: "p", name: "P", description: "", createdAt }]);
        case call:
          asked++;
          return status === 200 ? ok(thing) : route.fulfill({ status, json: { error: { code: status === 404 ? "NOT_FOUND" : "BROKEN", message: "no" } } });
      }
      return ok([]);
    });
    const again = () => page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
    const title = page.getByRole("heading", { name: /thing-one/ });
    await page.goto(path);
    await expect(title).toBeVisible();
    const stale = page.getByText("최신 상태를 불러오지 못했습니다");
    await expect(stale).toHaveCount(0);
    status = 500;
    await again();
    await expect(stale).toBeVisible({ timeout: 25_000 }); // queries are tried again before they fail
    await expect(title).toBeVisible();
    status = 200;
    await again();
    await expect(stale).toHaveCount(0);
    status = 404;
    await again();
    await expect(title).toHaveCount(0, { timeout: 25_000 });
    await expect(page.getByRole("alert")).toBeVisible();
    // It does not come back when the next request fails for another reason.
    status = 500;
    asked = 0;
    await again();
    await expect.poll(() => asked, { timeout: 25_000 }).toBeGreaterThanOrEqual(2);
    await page.waitForTimeout(500);
    await expect(title).toHaveCount(0);
    await expect(page.getByRole("alert")).toBeVisible();
  });
}

// What is gone does not come back: asking again and again would show the page as loading each time.
for (const [name, path] of [...pages.slice(0, 4), ["load balancer", "/projects/p/load-balancers/x"], ["container", "/projects/p/containers/x"], ["Kubernetes cluster", "/projects/p/kubernetes/x"]] as Array<[string, string]>) {
  test(`the page of a ${name} that is gone says so and stays still`, async ({ page }) => {
    let asked = 0;
    await page.clock.install();
    await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
    await page.route("**/api/v1/**", (route) => {
      const ok = (data: unknown) => route.fulfill({ json: { data } });
      const call = new URL(route.request().url()).pathname.replace("/api/v1", "");
      switch (call) {
        case "/health":
          return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, containers: true, kubernetes: true } });
        case "/auth/me":
          return ok({ id: "jun", displayName: "Jun", role: "user", mustChangePassword: false });
        case "/projects":
          return ok([{ id: "p", name: "P", description: "", createdAt }]);
      }
      if (call.endsWith("/x")) {
        asked++;
        return route.fulfill({ status: 404, json: { error: { code: "NOT_FOUND", message: "no" } } });
      }
      return ok([]);
    });
    await page.goto(path);
    await expect(page.getByRole("alert").first()).toBeVisible();
    const before = asked;
    for (let i = 0; i < 10; i++) {
      await page.clock.runFor(5_000);
      await page.waitForTimeout(50);
    }
    expect(asked).toBe(before);
    await expect(page.getByRole("alert").first()).toBeVisible();
  });
}

test("a VPC is not deleted before its security groups are known, and subnets stay usable when only a refresh fails", async ({ page }) => {
  let networks = 200;
  let answerGroups = () => {};
  const waiting = new Promise<void>((resolve) => (answerGroups = resolve));
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const ok = (data: unknown) => route.fulfill({ json: { data } });
    switch (new URL(route.request().url()).pathname.replace("/api/v1", "")) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
      case "/auth/me":
        return ok({ id: "jun", displayName: "Jun", role: "user", mustChangePassword: false });
      case "/projects":
        return ok([{ id: "p", name: "P", description: "", createdAt }]);
      case "/projects/p/networks":
        return networks === 200 ? ok([{ ...own, id: "n", name: "net", cidr: "10.0.0.0/16" }]) : route.fulfill({ status: networks, json: { error: { code: "BROKEN", message: "no" } } });
      case "/projects/p/networks/n/subnets":
        return ok([{ ...own, id: "s", networkId: "n", name: "sub", cidr: "10.0.0.0/24", type: "private" }]);
      case "/projects/p/security-groups":
        await waiting;
        return ok([{ ...own, id: "g", networkId: "n", name: "web-group", isDefault: false, rules: [] }]);
    }
    return ok([]);
  });
  await page.goto("/projects/p/vpcs/n");
  const remove = page.getByRole("button", { name: "VPC 삭제" });
  await expect(remove).toBeDisabled();
  answerGroups();
  await remove.click();
  await expect(page.getByRole("dialog")).toContainText("web-group");
  await expect(page.getByRole("dialog")).not.toContainText("불러오지 못했습니다");

  await page.goto("/projects/p/subnets");
  await page.getByRole("row", { name: /sub/ }).getByRole("checkbox").check();
  networks = 500;
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect(page.getByText("최신 상태를 불러오지 못했습니다")).toBeVisible({ timeout: 25_000 });
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await expect(page.locator(".list-card-count")).toHaveText("(1)");
});

// A volume a VM still has, though recorded as detached, stays detaching however long one waits; the page says which
// VM has it.
test("a detaching volume says which virtual machine still has it", async ({ page }) => {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const ok = (data: unknown) => route.fulfill({ json: { data } });
    switch (new URL(route.request().url()).pathname.replace("/api/v1", "")) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true } });
      case "/auth/me":
        return ok({ id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false });
      case "/projects":
        return ok([{ id: "p", name: "P", description: "", createdAt }]);
      case "/projects/p/volumes/x":
        return ok({ ...own, status: "Detaching", statusMessage: "virtual machine p-db still has it", sizeBytes: 2 ** 30 });
    }
    return ok([]);
  });
  await page.goto("/projects/p/volumes/x");
  await expect(page.getByRole("heading", { name: /thing-one/ })).toBeVisible();
  await expect(page.getByText("virtual machine p-db still has it")).toBeVisible();
});
