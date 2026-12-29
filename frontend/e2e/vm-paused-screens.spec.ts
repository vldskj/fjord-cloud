import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// A VM KubeVirt paused, on a disk error or because someone paused it in the cluster: the screens show it paused and
// why, offer no console or restart, and stop it as any other VM, with a force stop once it is stopping.
const createdAt = "2026-12-27T05:20:00Z";

// lag is how many reads of the VM after the stop still find the VM as it was, as KubeVirt takes a moment to mark it stopping.
async function serve(page: Page, pauseReason: string, status = "Paused", lag = 0) {
  const state = { status, calls: [] as string[], lag: 0 };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, code = 200) => route.fulfill({ status: code, json: { data } });
    const vm = () => ({ id: "p-web-01", projectId: "p", name: "web-01", imageId: "p-ubuntu", machineTypeId: "small", subnetId: "",
      status: state.status, createdAt, cpu: 1, memoryBytes: 1024 ** 3, rootDiskBytes: 10 * 1024 ** 3, osType: "linux", firmware: "bios" });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}`);
      if (path.endsWith("/stop")) {
        state.lag = lag;
        state.status = lag === 0 ? "Stopping" : state.status;
      }
      return route.fulfill({ status: 202 });
    }
    if (state.lag > 0 && path === "vms/p-web-01") {
      const shown = vm();
      state.status = --state.lag === 0 ? "Stopping" : state.status;
      return reply({ virtualMachine: shown, runtimeStatus: shown.status, failureReason: "", failureMessage: "", vmiPhase: "Running", vmiIp: "",
        nodeName: "", dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: true, events: [], volumes: [],
        securityGroups: [] });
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
      return reply([vm()]);
    }
    if (path === "vms/p-web-01") {
      return reply({ virtualMachine: vm(), runtimeStatus: state.status, pauseReason: state.status === "Paused" ? pauseReason : undefined,
        failureReason: "", failureMessage: "", vmiPhase: "Running", vmiIp: "", nodeName: "", dataVolumePhase: "", dataVolumeStatus: "",
        // As the API: a console opens on a running instance that is not paused (backend/internal/kubevirt/paused.go).
        pvcPhase: "", pvcCapacity: "", consoleAvailable: state.status === "Stopping", events: [], volumes: [], securityGroups: [] });
    }
    return reply([]);
  });
  return state;
}

for (const [reason, text] of [
  ["IOError", "디스크 오류로 멈췄습니다"],
  ["User", "클러스터에서 일시 정지했습니다"],
  ["Other", "일시 정지됐습니다"],
]) {
  test(`a VM paused (${reason}) shows why, and stops with a force stop to follow`, async ({ page }) => {
    const state = await serve(page, reason);
    await page.goto("/projects/p/vms/p-web-01");
    await expect(page.getByText("일시 정지됨").first()).toBeVisible();
    await expect(page.getByText(text, { exact: true })).toBeVisible();
    await expect(page.getByRole("button", { name: "콘솔" })).toBeDisabled();
    await expect(page.getByRole("button", { name: "콘솔" })).toHaveAttribute("title", "일시 정지된 가상 머신은 콘솔을 열 수 없습니다");
    await expect(page.getByRole("button", { name: "다시 시작" })).toBeDisabled();
    await expect(page.getByRole("button", { name: "강제 중지" })).toHaveCount(0);

    await page.getByRole("button", { name: "중지", exact: true }).click();
    await page.getByRole("dialog").getByRole("button", { name: "중지", exact: true }).click();
    await expect.poll(() => state.calls).toEqual(["POST vms/p-web-01/stop"]);
    await expect(page.getByText("중지 중").first()).toBeVisible();
    await expect(page.getByText(text, { exact: true })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "강제 중지" })).toBeVisible();
    // Its guest still runs while it stops: a guest that does not shut down is watched from its console.
    await expect(page.getByRole("button", { name: "콘솔" })).toBeEnabled();
  });
}

test("the dashboard counts a paused VM among those that need attention", async ({ page }) => {
  await serve(page, "IOError");
  await page.goto("/projects/p");
  const attention = page.getByRole("link", { name: /주의 필요/ });
  await expect(attention).toContainText("1");
  await expect(attention).toContainText("web-01");
});

test("a paused VM is stopped from the list", async ({ page }) => {
  const state = await serve(page, "IOError");
  await page.goto("/projects/p/vms");
  await expect(page.getByRole("row", { name: /web-01/ }).getByText("일시 정지됨")).toBeVisible();
  await page.getByRole("checkbox", { name: /web-01/ }).check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /^중지/ }).click();
  await page.getByRole("dialog").getByRole("button", { name: /중지/ }).click();
  await expect.poll(() => state.calls).toEqual(["POST vms/p-web-01/stop"]);
});

// Read right after the stop, the VM may still be running; the screen asks again soon rather than a whole list interval
// (15 s) later, so "중지 중" and the force stop show without a wait.
test("a VM still running just after its stop shows as stopping soon", async ({ page }) => {
  await serve(page, "", "Running", 1);
  await page.goto("/projects/p/vms/p-web-01");
  await expect(page.getByText("실행 중").first()).toBeVisible();
  await page.getByRole("button", { name: "중지", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "중지", exact: true }).click();
  await expect(page.getByRole("button", { name: "강제 중지" })).toBeVisible({ timeout: 8000 });
});
