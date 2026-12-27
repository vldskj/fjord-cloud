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

const healthFailure = "이 클러스터에서 쓸 수 있는 기능을 불러오지 못했습니다";
const network = { id: "net1", projectId: "platform", name: "vpc-one", cidr: "10.1.0.0/16", status: "Ready", createdAt };
const subnet = { id: "sub1", networkId: "net1", name: "pub", cidr: "10.1.1.0/24", type: "public", status: "Ready", createdAt };
const vm = { id: "vm1", projectId: "platform", name: "web-one", status: "Running", runtimeStatus: "Running", subnetId: "sub1", createdAt };
const address = { id: "fip1", projectId: "platform", address: "203.0.113.7", status: "Available", createdAt };

test("features stay in reach when the API does not say which there are", async ({ page }) => {
  let broken = true;
  await page.route("**/api/v1/health", (route) =>
    broken
      ? route.fulfill({ status: 500, json: { error: { code: "HEALTH_UNAVAILABLE", message: "failed" } } })
      : route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: false, containers: false } }),
  );
  await page.route("**/api/v1/projects/platform/snapshots", (route) => route.fulfill({ json: { data: [snapshot] } }));
  await page.route("**/api/v1/projects/platform/containers", (route) => route.fulfill({ json: { data: [] } }));
  await page.route("**/api/v1/projects/platform/volumes/v1", (route) => route.fulfill({ json: { data: volume } }));
  await page.route("**/api/v1/projects/platform/volumes", (route) => route.fulfill({ json: { data: [volume] } }));
  await page.goto("/projects/platform/snapshots");
  const notice = page.getByRole("alert").filter({ hasText: healthFailure });
  await expect(notice).toBeVisible();
  await expect(page.getByRole("row", { name: /snap-one/ })).toBeVisible();
  await expect(page.getByText("스냅샷을 지원하지 않습니다")).toHaveCount(0);
  const menu = page.getByRole("navigation", { name: "주 메뉴" });
  await expect(menu.getByRole("link", { name: "스냅샷" })).toBeVisible();
  await menu.getByRole("link", { name: "컨테이너" }).click();
  await expect(page.getByText("컨테이너가 없습니다")).toBeVisible();
  await expect(notice).toBeVisible();
  await page.goto("/projects/platform/volumes/v1");
  await expect(page.getByRole("button", { name: "스냅샷 뜨기" })).toBeVisible();

  // Once it says so, what the cluster does not have goes.
  broken = false;
  await notice.getByRole("button", { name: "다시 시도" }).click();
  await expect(notice).toHaveCount(0);
  await expect(menu.getByRole("link", { name: "컨테이너" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "스냅샷 뜨기" })).toHaveCount(0);
  await page.goto("/projects/platform/snapshots");
  await expect(page.getByText("스냅샷을 지원하지 않습니다")).toBeVisible();

  // What was read once goes on being used.
  broken = true;
  const failed = page.waitForResponse((response) => response.url().endsWith("/api/v1/health") && response.status() === 500);
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await failed;
  await expect(page.getByText("스냅샷을 지원하지 않습니다")).toBeVisible();
  await expect(notice).toHaveCount(0);
});

test("a volume's dialogs say that the VMs did not load, and take them once they do", async ({ page }) => {
  let broken = true;
  await page.route("**/api/v1/projects/platform/volumes/v1", (route) => route.fulfill({ json: { data: volume } }));
  await page.route("**/api/v1/projects/platform/volumes", (route) => route.fulfill({ json: { data: [volume] } }));
  await page.route("**/api/v1/projects/platform/vms", (route) =>
    broken ? route.fulfill({ status: 500, json: { error: { code: "VMS_UNAVAILABLE", message: "failed" } } }) : route.fulfill({ json: { data: [vm] } }),
  );
  const dialog = page.getByRole("dialog");
  const notice = dialog.getByRole("alert").filter({ hasText: "가상 머신 목록을 불러오지 못했습니다" });
  await page.goto("/projects/platform/volumes");
  await page.getByRole("button", { name: "볼륨 만들기" }).click();
  await expect(notice).toBeVisible({ timeout: 20_000 });
  await dialog.getByRole("button", { name: "취소" }).click();

  await page.goto("/projects/platform/volumes/v1");
  await page.getByRole("button", { name: "가상 머신에 붙이기" }).click();
  await expect(notice).toBeVisible({ timeout: 20_000 });
  await expect(dialog.getByText("이 프로젝트에 가상 머신이 없습니다")).toHaveCount(0);
  const submit = dialog.getByRole("button", { name: "붙이기", exact: true });
  await expect(submit).toBeDisabled();
  broken = false;
  await notice.getByRole("button", { name: "다시 시도" }).click();
  await expect(dialog.getByLabel("가상 머신")).toHaveValue("vm1");
  await expect(submit).toBeEnabled();
});

for (const [name, path] of [
  ["load balancer", "/projects/platform/load-balancers/new"],
  ["container", "/projects/platform/containers/new"],
]) {
  test(`making a ${name} says that the floating IPs did not load`, async ({ page }) => {
    let broken = true;
    await page.route("**/api/v1/projects/platform/networks", (route) => route.fulfill({ json: { data: [network] } }));
    await page.route("**/api/v1/projects/platform/networks/net1/subnets", (route) => route.fulfill({ json: { data: [subnet] } }));
    await page.route("**/api/v1/projects/platform/floating-ips", (route) =>
      broken
        ? route.fulfill({ status: 500, json: { error: { code: "FLOATING_IPS_UNAVAILABLE", message: "failed" } } })
        : route.fulfill({ json: { data: [address] } }),
    );
    await page.goto(path);
    const notice = page.getByRole("alert").filter({ hasText: "플로팅 IP 목록을 불러오지 못했습니다" });
    await expect(notice).toBeVisible({ timeout: 20_000 });
    broken = false;
    await notice.getByRole("button", { name: "다시 시도" }).click();
    await expect(notice).toHaveCount(0);
    await expect(page.getByLabel("플로팅 IP").getByRole("option", { name: address.address })).toBeAttached();
  });
}

test("attaching a floating IP says that the load balancers did not load, and still offers the VMs", async ({ page }) => {
  await page.route("**/api/v1/projects/platform/networks", (route) => route.fulfill({ json: { data: [network] } }));
  await page.route("**/api/v1/projects/platform/networks/net1/subnets", (route) => route.fulfill({ json: { data: [subnet] } }));
  await page.route("**/api/v1/projects/platform/floating-ips", (route) => route.fulfill({ json: { data: [address] } }));
  await page.route("**/api/v1/projects/platform/vms", (route) => route.fulfill({ json: { data: [vm] } }));
  await page.goto("/projects/platform/floating-ips");
  await page.getByRole("row", { name: /203\.0\.113\.7/ }).getByRole("button", { name: "연결" }).click();
  const dialog = page.getByRole("dialog");
  const notice = dialog.getByRole("alert").filter({ hasText: "로드 밸런서 목록을 불러오지 못했습니다" });
  await expect(notice).toBeVisible({ timeout: 20_000 });
  await expect(notice.getByRole("button", { name: "다시 시도" })).toBeVisible();
  await expect(dialog.getByRole("option", { name: /web-one/ })).toBeAttached();
});

test("the VPC filter says that the VPCs did not load", async ({ page }) => {
  await page.route("**/api/v1/projects/platform/vms", (route) => route.fulfill({ json: { data: [vm] } }));
  await page.goto("/projects/platform/vms");
  await expect(page.getByLabel("VPC").getByRole("option", { name: "불러오지 못했습니다" })).toBeAttached({ timeout: 20_000 });
  await expect(page.getByRole("row", { name: /web-one/ })).not.toContainText("sub1");
});
