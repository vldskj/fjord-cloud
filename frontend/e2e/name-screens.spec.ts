import { expect, test, type Page } from "@playwright/test";

// Screens show names. An ID stands in only for what is gone or could not be read, never while the names are loading.
// No cluster is needed.
const createdAt = "2026-12-24T00:00:00Z";
const vm = {
  id: "vm-1", projectId: "p", name: "web-1", imageId: "img-1", machineTypeId: "mt-1", subnetId: "net-1-front", status: "Running",
  cpu: 1, memoryBytes: 1 << 30, rootDiskBytes: 1 << 30, createdAt,
};
const image = { id: "img-1", projectId: "p", name: "Ubuntu", osType: "linux", scope: "project", format: "disk", status: "Ready", createdAt };
const type = { id: "mt-1", name: "Small", cpu: 1, memoryBytes: 1 << 30, rootDiskBytes: 1 << 30, enabled: true };
const network = { id: "net-1", projectId: "p", name: "vpc-one", cidr: "10.0.0.0/16", status: "Ready", createdAt };
const subnet = { id: "net-1-front", networkId: "net-1", projectId: "p", name: "front", cidr: "10.0.0.0/24", type: "private", status: "Ready", createdAt };
const volume = { id: "vol-1", projectId: "p", name: "data-1", sizeBytes: 1 << 30, status: "InUse", vmId: "vm-1", devicePath: "/dev/disk/by-id/x", createdAt };

type Answers = Record<string, unknown>;
const lists: Answers = {
  "/projects": [{ id: "p", name: "P", description: "", createdAt }],
  "/projects/p/vms": [vm],
  "/projects/p/vms/vm-1": { virtualMachine: vm, runtimeStatus: "Running", network, subnet, events: [] },
  "/projects/p/images": [image],
  "/machine-types": [type],
  "/projects/p/networks": [network],
  "/projects/p/networks/net-1/subnets": [subnet],
  "/projects/p/volumes": [volume],
  "/projects/p/volumes/vol-1": volume,
};

// open shows a page whose held lists answer only after release. An answer of 500 is a failure.
async function open(page: Page, path: string, held: string[] = [], answers: Answers = {}) {
  let release = () => {};
  const released = new Promise<void>((resolve) => (release = resolve));
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const call = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (held.includes(call)) {
      await released;
    }
    if (call === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
    }
    if (call === "/auth/me") {
      return route.fulfill({ json: { data: { id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false } } });
    }
    const all = { ...lists, ...answers };
    if (all[call] === 500) {
      return route.fulfill({ status: 500, json: { error: { code: "BROKEN", message: "no" } } });
    }
    return route.fulfill({ json: { data: call in all ? all[call] : [] } });
  });
  await page.goto(path);
  return release;
}

const names = ["/projects/p/images", "/machine-types", "/projects/p/networks"];

test("the VM list shows no IDs while names load", async ({ page }) => {
  const release = await open(page, "/projects/p/vms", names);
  const row = page.getByRole("row", { name: /web-1/ });
  await expect(row.getByText("불러오는 중")).toHaveCount(3);
  await expect(row).not.toContainText(/img-1|mt-1|net-1-front/);
  release();
  await expect(row).toContainText("Ubuntu");
  await expect(row).toContainText("Small");
  await expect(row).toContainText("vpc-one / front");
});

test("the VM page shows no IDs while names load", async ({ page }) => {
  const release = await open(page, "/projects/p/vms/vm-1", names);
  const main = page.getByRole("main");
  await expect(page.getByRole("heading", { name: "web-1" })).toBeVisible();
  await expect(main).toContainText("불러오는 중");
  await expect(main).not.toContainText(/img-1|mt-1/);
  release();
  await expect(main).toContainText("Ubuntu");
  await expect(main).toContainText("Small");
});

test("what is gone keeps its ID", async ({ page }) => {
  await open(page, "/projects/p/vms", [], { "/projects/p/images": [], "/projects/p/networks/net-1/subnets": [] });
  const row = page.getByRole("row", { name: /web-1/ });
  await expect(row).toContainText("img-1");
  await expect(row).toContainText("net-1-front");
  await expect(row).toContainText("Small");
});

for (const path of ["/projects/p/volumes", "/projects/p/volumes/vol-1"]) {
  test(`${path} shows no VM ID while names load`, async ({ page }) => {
    const release = await open(page, path, ["/projects/p/vms"]);
    const link = page.getByRole("main").locator('a[href$="/vms/vm-1/volumes"]').first();
    await expect(link).toHaveText("불러오는 중");
    release();
    await expect(link).toHaveText("web-1");
  });
}

test("a volume being detached names its VM", async ({ page }) => {
  const detaching = { ...volume, vmId: undefined, status: "Detaching", statusMessage: "virtual machine vm-1 still uses it" };
  await open(page, "/projects/p/volumes/vol-1", [], { "/projects/p/volumes/vol-1": detaching });
  await expect(page.getByText("아직 가상 머신 web-1에 연결되어 있습니다")).toBeVisible();
  await expect(page.getByText(/still uses it/)).toHaveCount(0);
});

test("a list that failed does not go back to loading at a refresh", async ({ page }) => {
  await open(page, "/projects/p/vms", [], { "/projects/p/images": 500 });
  const row = page.getByRole("row", { name: /web-1/ });
  await expect(row).toContainText("img-1", { timeout: 25_000 }); // queries are tried again before they fail
  let texts = "";
  const asked = page.waitForRequest("**/projects/p/images");
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await asked;
  for (let i = 0; i < 10; i++) {
    texts += await row.innerText();
    await page.waitForTimeout(50);
  }
  expect(texts).toContain("img-1");
  expect(texts).not.toContain("불러오는 중");
});

test("a subnet waits only for its own VPC", async ({ page }) => {
  const other = { ...network, id: "net-2", name: "vpc-two" };
  await open(page, "/projects/p/vms", ["/projects/p/networks/net-2/subnets"], { "/projects/p/networks": [network, other], "/projects/p/networks/net-1/subnets": [] });
  await expect(page.getByRole("row", { name: /web-1/ })).toContainText("net-1-front");
});

test("a sentence has the VM's ID while names load", async ({ page }) => {
  await open(page, "/projects/p/volumes/vol-1", ["/projects/p/vms"]);
  await page.getByRole("button", { name: "떼기" }).click();
  await expect(page.getByRole("dialog")).toContainText("가상 머신 vm-1에서 이 볼륨을 뗍니다");
});
