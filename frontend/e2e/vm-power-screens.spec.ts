import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { shot } from "./shot";

// A VM that the cluster cannot start, or cannot tell of, with the API answered here.
const createdAt = "2026-12-31T05:20:00Z";

async function serve(page: Page, status: string, detail: Record<string, unknown> = {}) {
  const calls: string[] = [];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const vm = { id: "p-web-01", projectId: "p", name: "web-01", imageId: "i", machineTypeId: "small", subnetId: "", status, createdAt,
      cpu: 1, memoryBytes: 1024 ** 3, rootDiskBytes: 10 * 1024 ** 3, osType: "linux", firmware: "bios" };
    if (request.method() !== "GET") {
      calls.push(`${request.method()} ${path}`);
      return route.fulfill({ status: 202 });
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
    }
    const answers: Record<string, unknown> = {
      "/auth/me": { id: "minji", displayName: "김민지", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "Platform" }],
      vms: [vm],
      "vms/p-web-01": { virtualMachine: vm, runtimeStatus: status, failureReason: "", failureMessage: "", vmiPhase: "", vmiIp: "", nodeName: "",
        dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [], securityGroups: [], ...detail },
    };
    return route.fulfill({ json: { data: answers[path] ?? [] } });
  });
  return calls;
}

for (const [failureReason, text] of [
  ["CrashLoopBackOff", "계속 다시 시도하는 중입니다"],
  ["ImagePullBackOff", "필요한 이미지를 받지 못해 다시 시도하는 중입니다"],
]) {
  test(`a VM that does not come up (${failureReason}) says why, and can be stopped or deleted`, async ({ page }) => {
    const calls = await serve(page, "Failed", { failureReason });
    await page.goto("/projects/p/vms/p-web-01");
    await expect(page.getByText("가상 머신을 시작하지 못했습니다")).toBeVisible();
    await expect(page.getByText(text, { exact: true })).toBeVisible();
    await expect(page.getByText(failureReason)).toHaveCount(0);
    await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
    await shot(page, `vm-not-starting-${failureReason}`);
    await page.getByRole("button", { name: "중지", exact: true }).click();
    await page.getByRole("dialog").getByRole("button", { name: "중지", exact: true }).click();
    await expect.poll(() => calls).toEqual(["POST vms/p-web-01/stop"]);
  });
}

test("a VM that does not come up is stopped from the list", async ({ page }) => {
  const calls = await serve(page, "Failed");
  await page.goto("/projects/p/vms");
  await page.getByRole("checkbox", { name: /web-01/ }).check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /^중지/ }).click();
  await page.getByRole("dialog").getByRole("button", { name: /중지/ }).click();
  await expect.poll(() => calls).toEqual(["POST vms/p-web-01/stop"]);
});

// Right after a restart was asked for the VM still says that it runs.
test("a VM that is being restarted is not restarted again, and can be stopped", async ({ page }) => {
  await serve(page, "Running", { restarting: true, vmiPhase: "Running" });
  await page.goto("/projects/p/vms/p-web-01");
  const restart = page.getByRole("button", { name: "다시 시작", exact: true });
  await expect(restart).toBeDisabled();
  await expect(restart).toHaveAttribute("title", "가상 머신을 다시 시작하는 중입니다");
  await expect(page.getByRole("button", { name: "중지", exact: true })).toBeEnabled();
});

test("a VM that the cluster cannot tell of is not called failed, and can be stopped", async ({ page }) => {
  await serve(page, "Unknown");
  await page.goto("/projects/p/vms/p-web-01");
  await expect(page.getByText("확인 안 됨").first()).toBeVisible();
  await expect(page.getByText("가상 머신을 시작하지 못했습니다")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "중지", exact: true })).toBeEnabled();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await expect(page.getByRole("button", { name: "다시 시작" })).toBeDisabled();
});
