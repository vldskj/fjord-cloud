import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// A VM with a disk that could not be made does not start: its page says which one and what to do, and a start or restart
// that is refused for it says so too.
type Shown = { status: string; failedDisk?: { kind: string; name?: string }; refusal?: { code: string; name?: string } };

async function serve(page: Page, shown: Shown) {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    const vm = { id: "p-web-01", projectId: "p", name: "web-01", imageId: "p-ubuntu", machineTypeId: "small", subnetId: "", status: shown.status,
      createdAt: "2026-12-28T05:20:00Z", cpu: 1, memoryBytes: 1024 ** 3, rootDiskBytes: 10 * 1024 ** 3, osType: "linux", firmware: "bios" };
    if (request.method() !== "GET") {
      return route.fulfill({ status: 409, json: { error: { message: "refused", ...shown.refusal } } });
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
    }
    if (path === "/auth/me") {
      return reply({ id: "minji", displayName: "김민지", role: "user", mustChangePassword: false });
    }
    if (path === "/projects") {
      return reply([{ id: "p", name: "Platform" }]);
    }
    if (path === "vms") {
      return reply([vm]);
    }
    if (path === "vms/p-web-01") {
      return reply({ virtualMachine: vm, runtimeStatus: shown.status, failureReason: "NotAllDVsReady", failureMessage: "in the cluster's words", vmiPhase: "",
        vmiIp: "", nodeName: "", dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [],
        securityGroups: [], failedDisk: shown.failedDisk });
    }
    return reply([]);
  });
}

for (const [kind, text] of [
  ["volume", "만들지 못한 디스크: data-1. 떼면 켜집니다"],
  ["media", "CD-ROM에 넣은 ISO를 복사하지 못했습니다. 빼면 켜집니다"],
  ["installIso", "CD-ROM에 넣은 ISO를 복사하지 못했습니다. 중지하고 뺀 뒤 시작하세요"],
  ["root", "루트 디스크를 만들지 못했습니다"],
]) {
  test(`the page of a VM that does not start names the disk: ${kind}`, async ({ page }) => {
    await serve(page, { status: "Failed", failedDisk: { kind, name: kind === "volume" ? "data-1" : undefined } });
    await page.goto("/projects/p/vms/p-web-01");
    await expect(page.getByText(text)).toBeVisible();
    await expect(page.getByText("가상 머신을 시작하지 못했습니다")).toHaveCount(1);
    await expect(page.getByText("in the cluster's words")).toHaveCount(0);
    if (process.env.SHOTS) {
      await page.screenshot({ path: `${process.env.SHOTS}/vm-failed-disk-${kind}.png` });
    }
  });
}

test("a start and a restart that a disk is in the way of say so", async ({ page }) => {
  const shown: Shown = { status: "Stopped", refusal: { code: "VM_DISK_FAILED", name: "data-1" } };
  await serve(page, shown);
  await page.goto("/projects/p/vms/p-web-01");
  await page.getByRole("button", { name: "시작", exact: true }).click();
  await expect(page.getByText("만들지 못한 디스크: data-1. 떼고 시작하세요")).toBeVisible();
  shown.status = "Running";
  shown.refusal = { code: "VM_ROOT_DISK_FAILED_RUNNING" };
  await page.reload();
  await page.getByRole("button", { name: "다시 시작", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "다시 시작", exact: true }).click();
  await expect(page.getByText("루트 디스크에 문제가 있어, 끄면 다시 켜지지 않습니다. 데이터를 먼저 옮겨 두세요")).toBeVisible();
});
