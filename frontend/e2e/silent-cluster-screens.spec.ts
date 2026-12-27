import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// What the screens show of a cluster that did not answer in time, with the API answered here.

const createdAt = "2026-12-26T05:20:00Z";
const vm = { id: "x", projectId: "p", name: "web", imageId: "i", subnetId: "s", status: "Running", createdAt, cpu: 2, memoryBytes: 2 ** 32, rootDiskBytes: 2 ** 35, osType: "linux", firmware: "bios" };
const subnet = { id: "s", projectId: "p", networkId: "n", name: "app", cidr: "10.0.1.0/24", gateway: "10.0.1.1", type: "public", status: "Unknown", createdAt };
const network = { id: "n", projectId: "p", name: "vpc-one", cidr: "10.0.0.0/16", status: "Unknown", createdAt };
const read = { virtualMachine: vm, runtimeStatus: "Running", vmiPhase: "Running", vmiIp: "10.0.1.7", nodeName: "node-1", events: [], subnet, network, securityGroups: [], consoleAvailable: true };
const unread = { virtualMachine: { ...vm, status: "Unknown" }, runtimeStatus: "Unknown", vmiPhase: "", vmiIp: "", nodeName: "", events: [], subnet, network, securityGroups: [], stateUnread: true };
const stale = "최신 상태를 불러오지 못했습니다";

async function serve(page: Page, answers: Record<string, unknown>) {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, publicSubnets: true, floatingIps: true, snapshots: true, containers: false, kubernetes: false, unread: ["snapshots"] } });
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "minji", displayName: "김민지", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "Platform" }],
      ...answers,
    };
    return route.fulfill({ json: { data: all[path] ?? [] } });
  });
}

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/silent-${name}.png` });
  }
};
const again = (page: Page) => page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));

test("a VM keeps what was read before while the cluster does not answer", async ({ page }) => {
  const answers: Record<string, unknown> = { "/projects/p/vms/x": read };
  await serve(page, answers);
  await page.goto("/projects/p/vms/x");
  await expect(page.getByText("10.0.1.7")).toBeVisible();
  await expect(page.getByText(stale)).toHaveCount(0);
  answers["/projects/p/vms/x"] = { ...unread, floatingIp: { id: "f", address: "192.0.2.7" } };
  await again(page);
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByText("10.0.1.7")).toBeVisible();
  await expect(page.getByText("192.0.2.7")).toBeVisible(); // the database knows it
  await expect(page.getByRole("button", { name: "콘솔 연결", exact: true })).toBeEnabled();
  answers["/projects/p/vms/x"] = { ...read, runtimeStatus: "Stopped", vmiIp: "" };
  await again(page);
  await expect(page.getByText(stale)).toHaveCount(0);
  await expect(page.getByRole("button", { name: "시작", exact: true })).toBeEnabled();
});

test("a VM that was never read is shown with what the database has", async ({ page }) => {
  await serve(page, { "/projects/p/vms/x": unread });
  await page.goto("/projects/p/vms/x");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("heading", { name: /web/ })).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: "IP" }).first()).toContainText("확인 안 됨");
  await shot(page, "vm");
  await page.goto("/projects/p/vms/x/events");
  await expect(page.getByText("최근 이벤트가 없습니다")).toHaveCount(0);
});

test("VPCs and subnets are neither ready nor in the way", async ({ page }) => {
  const image = { id: "i", name: "ubuntu", status: "Ready", format: "qcow2", scope: "public", createdAt };
  let asked = 0;
  await serve(page, { "/projects/p/networks": [network], "/projects/p/networks/n/subnets": [subnet], "/projects/p/images": [image] });
  page.on("request", (request) => { asked += request.url().endsWith("/projects/p/networks") ? 1 : 0; });
  await page.goto("/projects/p/vpcs");
  const row = page.getByRole("row").filter({ hasText: "vpc-one" });
  await expect(row).toContainText("확인 안 됨");
  await expect(page.getByRole("button", { name: "VPC 만들기" })).toBeEnabled();
  await row.getByRole("checkbox").check();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await shot(page, "vpcs");
  asked = 0;
  await expect.poll(() => asked, { timeout: 20_000 }).toBeGreaterThan(0); // it is asked again until it is known
  await page.goto("/projects/p/vpcs/n");
  await expect(page.getByRole("row").filter({ hasText: "10.0.1.0/24" })).toContainText("확인 안 됨");
  await page.goto("/projects/p/vms/new");
  await expect(page.getByRole("radio", { name: /app/ })).toBeEnabled();
});

test("a VM's address that could not be read is not taken for none", async ({ page }) => {
  const user = (id: string, privateIp: string) => ({ id, name: id, subnetId: "s", subnetName: "app", privateIp, securityGroups: [] });
  const group = { id: "g", projectId: "p", networkId: "n", networkName: "vpc-one", name: "group-one", createdAt, rules: [], containers: [] };
  const answers: Record<string, unknown> = { "/projects/p/security-groups/g": { ...group, vms: [user("vm-one", "")], addressesUnread: true } };
  await serve(page, answers);
  await page.goto("/projects/p/security-groups/g");
  await page.getByRole("tab", { name: /가상 머신/ }).click();
  const row = page.getByRole("row").filter({ hasText: "vm-one" });
  await expect(row).toContainText("확인 안 됨");
  await shot(page, "group");
  answers["/projects/p/security-groups/g"] = { ...group, vms: [user("vm-one", "")] };
  await again(page);
  await expect(row).toContainText("—");
});

test("snapshots say what is not known", async ({ page }) => {
  const snapshot = (id: string, status: string) => ({ id, projectId: "p", name: id, source: "volume", volumeId: "v", volumeName: "data", sizeBytes: 2 ** 30, status, createdAt, stateUnread: true });
  await serve(page, { "/projects/p/snapshots": [snapshot("old", "Ready"), snapshot("new", "Unknown")], "/projects/p/snapshots/new": snapshot("new", "Unknown") });
  await page.goto("/projects/p/snapshots");
  await expect(page.getByText(stale)).toBeVisible();
  await expect(page.getByRole("row").filter({ hasText: "new" })).toContainText("확인 안 됨");
  await expect(page.getByRole("row").filter({ hasText: "old" })).toContainText("사용 가능");
  await shot(page, "snapshots");
  await page.goto("/projects/p/snapshots/new");
  await expect(page.getByText(stale).first()).toBeVisible();
  await expect(page.locator(".dl-row").filter({ hasText: "확인 안 됨" })).toHaveCount(2);
});
