import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The VM detail screen with the API answered here: when it offers a force stop, and what it asks before one. That a
// force stop really ends a guest is tested by backend/e2e.
const createdAt = "2026-12-26T05:20:00Z";

async function serve(page: Page, status: string, vmiPhase = "Running") {
  const state = { status, calls: [] as string[] };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, code = 200) => route.fulfill({ status: code, json: { data } });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}`);
      if (path === "vms/p-win-01/force-stop") {
        state.status = state.status === "Deleting" ? "Deleting" : "Stopped";
      }
      return route.fulfill({ status: 202 });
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
    if (path === "vms/p-win-01") {
      const vm = { id: "p-win-01", projectId: "p", name: "win-01", imageId: "p-win", machineTypeId: "small", subnetId: "", status: state.status,
        createdAt, cpu: 2, memoryBytes: 4 * 1024 ** 3, rootDiskBytes: 40 * 1024 ** 3, osType: "windows", firmware: "uefi" };
      return reply({ virtualMachine: vm, runtimeStatus: state.status, failureReason: "", failureMessage: "", vmiPhase, vmiIp: "", nodeName: "",
        dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [], volumes: [], securityGroups: [] });
    }
    return reply([]);
  });
  return state;
}

for (const status of ["Stopping", "Deleting"]) {
  test(`a ${status} VM is forced off after a warning`, async ({ page }) => {
    const state = await serve(page, status);
    await page.goto("/projects/p/vms/p-win-01");
    await expect(page.getByText(status === "Stopping" ? "중지 중" : "삭제 중").first()).toBeVisible();
    await expect(page.getByRole("button", { name: "중지", exact: true })).toHaveCount(0);
    if (status === "Deleting") {
      await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
    }
    await page.getByRole("button", { name: "강제 중지" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByText("가상 머신 강제 중지")).toBeVisible();
    await expect(dialog.getByText("win-01의 전원을 바로 끕니다.")).toBeVisible();
    await expect(dialog.getByText("디스크에 쓰지 않은 데이터가 사라지거나 파일 시스템이 손상될 수 있습니다.")).toBeVisible();
    await dialog.getByRole("button", { name: "취소" }).click();
    expect(state.calls).toEqual([]);

    await page.getByRole("button", { name: "강제 중지" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "강제 중지" }).click();
    await expect.poll(() => state.calls).toEqual(["POST vms/p-win-01/force-stop"]);
  });
}

test("a running VM offers only the plain stop", async ({ page }) => {
  await serve(page, "Running");
  await page.goto("/projects/p/vms/p-win-01");
  await expect(page.getByRole("button", { name: "중지", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "강제 중지" })).toHaveCount(0);
});

test("a VM being deleted whose guest is gone already has no force stop", async ({ page }) => {
  await serve(page, "Deleting", "");
  await page.goto("/projects/p/vms/p-win-01");
  await expect(page.getByText("삭제 중").first()).toBeVisible();
  await expect(page.getByRole("button", { name: "강제 중지" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "중지", exact: true })).toBeDisabled();
});
