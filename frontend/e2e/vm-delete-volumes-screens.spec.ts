import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// What deleting VMs asks about their volumes, and the volume add dialog of a VM, with the API answered here. That the
// volumes really go with the VM is tested by the backend.
const createdAt = "2026-12-28T05:20:00Z";
const GiB = 1024 ** 3;

function vm(id: string, name: string) {
  return { id, projectId: "p", name, imageId: "p-ubuntu", machineTypeId: "small", subnetId: "", status: "Running", createdAt, cpu: 1,
    memoryBytes: GiB, rootDiskBytes: 20 * GiB, osType: "linux", firmware: "bios" };
}

// With web2Waits, the first delete of web-2 waits until state.release is called and is then refused, as one that must
// wait for another, so the dialog tries it again after web-1 has gone.
async function serve(page: Page, options: { free?: boolean; web2Waits?: boolean } = {}) {
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  const state = { calls: [] as string[], volumeReads: 0, volumesFail: false, volumes: [] as Array<Record<string, unknown>>, release, web2Held: false,
    snapshots: [] as Array<Record<string, unknown>>, snapshotsFail: false };
  state.volumes = [
    { id: "p-data", projectId: "p", name: "web-1-data", sizeBytes: 50 * GiB, vmId: "p-web-1", status: "InUse", devicePath: "/dev/sdb", createdAt },
    { id: "p-logs", projectId: "p", name: "web-1-logs", sizeBytes: 10 * GiB, vmId: "p-web-1", status: "InUse", devicePath: "/dev/sdc", createdAt },
    { id: "p-shared", projectId: "p", name: "shared-2", sizeBytes: 100 * GiB, vmId: "p-web-2", status: "InUse", devicePath: "/dev/sdb", createdAt },
    ...(options.free ? [{ id: "p-spare", projectId: "p", name: "spare", sizeBytes: 5 * GiB, status: "Available", devicePath: "", createdAt }] : []),
  ];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, code = 200) => route.fulfill({ status: code, json: { data } });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}${url.searchParams.has("volumes") ? ` volumes=${url.searchParams.get("volumes")}` : ""}`);
      if (options.web2Waits && path === "vms/p-web-2" && state.calls.filter((call) => call.startsWith("DELETE vms/p-web-2")).length === 1) {
        state.web2Held = true;
        await held;
        return route.fulfill({ status: 409, json: { error: { code: "VM_BUSY", message: "busy" } } });
      }
      return route.fulfill({ status: 202 });
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true } });
    }
    if (path === "snapshots") {
      return state.snapshotsFail ? route.fulfill({ status: 503, json: { error: { code: "SNAPSHOTS_UNAVAILABLE", message: "no" } } }) : reply(state.snapshots);
    }
    if (path === "/auth/me") {
      return reply({ id: "minji", displayName: "김민지", role: "user", mustChangePassword: false });
    }
    if (path === "/projects") {
      return reply([{ id: "p", name: "Platform" }]);
    }
    if (path === "vms") {
      return reply([vm("p-web-1", "web-1"), vm("p-web-2", "web-2"), vm("p-web-3", "web-3")]);
    }
    if (path === "volumes") {
      state.volumeReads++;
      if (state.volumesFail) {
        return route.fulfill({ status: 503, json: { error: { code: "VOLUMES_UNAVAILABLE", message: "no" } } });
      }
      return reply(state.volumes);
    }
    if (path === "vms/p-web-1") {
      return reply({ virtualMachine: vm("p-web-1", "web-1"), runtimeStatus: "Running", failureReason: "", failureMessage: "", vmiPhase: "Running",
        vmiIp: "", nodeName: "", dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [],
        volumes: [], securityGroups: [] });
    }
    return reply([]);
  });
  return state;
}

// readVolumesAgain has the screen read the volumes again, as it does every 15 seconds, and waits for the answer: when
// reading fails, for the one retry too, after which the screen takes the read for failed.
async function readVolumesAgain(page: Page, state: { volumeReads: number; volumesFail: boolean }) {
  const before = state.volumeReads;
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect.poll(() => state.volumeReads, { timeout: 30_000 }).toBeGreaterThanOrEqual(before + (state.volumesFail ? 2 : 1));
  await page.waitForTimeout(500);
}

async function openListDelete(page: Page, names: string[]) {
  await page.goto("/projects/p/vms");
  for (const name of names) {
    await page.getByRole("checkbox", { name: new RegExp(name) }).check();
  }
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /삭제/ }).click();
  return page.getByRole("dialog");
}

test("deleting VMs lists their volumes and keeps them unless asked", async ({ page }) => {
  const state = await serve(page);
  const dialog = await openListDelete(page, ["web-1", "web-2"]);
  await expect(dialog.getByText("web-1, web-2 을(를) 삭제합니다. 루트 디스크도 함께 지워지며 되돌릴 수 없습니다.")).toBeVisible();
  for (const [name, size] of [["web-1-data · web-1", "50 GiB"], ["web-1-logs · web-1", "10 GiB"], ["shared-2 · web-2", "100 GiB"]]) {
    await expect(dialog.getByRole("listitem").filter({ hasText: name }).filter({ hasText: size })).toBeVisible();
  }
  const check = dialog.getByRole("checkbox", { name: "붙은 볼륨 3개도 삭제" });
  await expect(check).not.toBeChecked();
  await expect(dialog.getByText("붙은 볼륨 3개는 남습니다.")).toBeVisible();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls.sort()).toEqual(["DELETE vms/p-web-1", "DELETE vms/p-web-2"]);
});

test("asked to, the delete takes the volumes shown with each VM", async ({ page }) => {
  const state = await serve(page);
  const dialog = await openListDelete(page, ["web-1", "web-2"]);
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 3개도 삭제" }).check();
  await expect(dialog.getByText("볼륨과 그 안의 데이터도 지웁니다. 되돌릴 수 없습니다. 볼륨의 스냅샷은 남습니다.")).toBeVisible();
  await expect(dialog.getByText("붙은 볼륨 3개는 남습니다.")).toHaveCount(0);
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls.sort()).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-logs", "DELETE vms/p-web-2 volumes=p-shared"]);
});

test("a VM without volumes asks nothing about them", async ({ page }) => {
  await serve(page);
  const dialog = await openListDelete(page, ["web-3"]);
  await expect(dialog.getByText("web-3 을(를) 삭제합니다. 루트 디스크도 함께 지워지며 되돌릴 수 없습니다.")).toBeVisible();
  await expect(dialog.getByRole("checkbox")).toHaveCount(0);
});

test("the detail screen's delete asks the same", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/vms/p-web-1");
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("listitem").filter({ hasText: "web-1-data · web-1" })).toBeVisible();
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-logs"]);
});

test("the volume add dialog opens on a new volume", async ({ page }) => {
  await serve(page, { free: true });
  await page.goto("/projects/p/vms/p-web-1/volumes");
  await page.getByRole("button", { name: "볼륨 추가" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: "볼륨 추가" })).toBeVisible();
  const modes = dialog.getByRole("radio");
  await expect(modes.first()).toHaveAccessibleName("새 볼륨");
  await expect(modes.first()).toBeChecked();
  await expect(dialog.getByRole("button", { name: "만들고 붙이기" })).toBeVisible();
  await dialog.getByText("있는 볼륨", { exact: true }).click();
  await expect(dialog.getByRole("radio", { name: "있는 볼륨" })).toBeChecked();
  await expect(dialog.getByRole("button", { name: "붙이기" })).toBeVisible();
});

test("with no free volume the existing choice is locked and says why", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/vms/p-web-1/volumes");
  await page.getByRole("button", { name: "볼륨 추가" }).click();
  const existing = page.getByRole("dialog").getByRole("radio", { name: "있는 볼륨" });
  await expect(existing).toBeDisabled();
  await expect(existing.locator("xpath=..")).toHaveAttribute("title", "붙일 수 있는 볼륨이 없습니다");
});

test("volumes shown and checked are still taken when reading them again fails", async ({ page }) => {
  const state = await serve(page);
  const dialog = await openListDelete(page, ["web-1"]);
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  state.volumesFail = true;
  await readVolumesAgain(page, state);
  await expect(dialog.getByRole("listitem").filter({ hasText: "web-1-data · web-1" })).toBeVisible();
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" })).toBeChecked();
  await expect(dialog.getByText("붙은 볼륨을 확인하지 못했습니다. 볼륨은 남습니다.")).toHaveCount(0);
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-logs"]);
});

test("volumes never read are not asked about and not taken", async ({ page }) => {
  const state = await serve(page);
  state.volumesFail = true;
  const dialog = await openListDelete(page, ["web-1"]);
  await expect(dialog.getByText("붙은 볼륨을 확인하지 못했습니다. 볼륨은 남습니다.")).toBeVisible();
  await expect(dialog.getByRole("checkbox")).toHaveCount(0);
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-1"]);
});

test("a volume attached after the box was checked unchecks it, and one detached is not sent", async ({ page }) => {
  const state = await serve(page);
  const dialog = await openListDelete(page, ["web-1"]);
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  state.volumes = state.volumes.filter((v) => v.id !== "p-logs");
  await readVolumesAgain(page, state);
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 1개도 삭제" })).toBeChecked();
  state.volumes.push({ id: "p-new", projectId: "p", name: "web-1-new", sizeBytes: GiB, vmId: "p-web-1", status: "InUse", devicePath: "/dev/sdd", createdAt });
  await readVolumesAgain(page, state);
  const check = dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" });
  await expect(check).not.toBeChecked();
  await expect(dialog.getByText("붙은 볼륨 2개는 남습니다.")).toBeVisible();
  await check.check();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-new"]);
});

test("a box checked and closed is off in the next VM's delete", async ({ page }) => {
  const state = await serve(page);
  let dialog = await openListDelete(page, ["web-1"]);
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  await dialog.getByRole("button", { name: "취소" }).click();
  await page.getByRole("checkbox", { name: /web-1/ }).uncheck();
  dialog = await openListDelete(page, ["web-2"]);
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 1개도 삭제" })).not.toBeChecked();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-2"]);

  await page.goto("/projects/p/vms/p-web-1");
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  dialog = page.getByRole("dialog");
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  await dialog.getByRole("button", { name: "취소" }).click();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" })).not.toBeChecked();
});

test("on the detail screen, reading again that fails keeps what is shown and sent the same", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/vms/p-web-1");
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" }).check();
  state.volumesFail = true;
  await readVolumesAgain(page, state);
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 2개도 삭제" })).toBeChecked();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.calls).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-logs"]);
});

test("a delete tried again takes the volumes as they were when delete was pressed, and the box is locked meanwhile", async ({ page }) => {
  const state = await serve(page, { web2Waits: true });
  const dialog = await openListDelete(page, ["web-1", "web-2"]);
  const check = dialog.getByRole("checkbox", { name: "붙은 볼륨 3개도 삭제" });
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.web2Held).toBe(true);
  await expect(check).toBeDisabled();
  await check.check({ force: true }).catch(() => {});
  state.release();
  await expect.poll(() => state.calls.length).toBe(3);
  expect(state.calls.sort()).toEqual(["DELETE vms/p-web-1", "DELETE vms/p-web-2", "DELETE vms/p-web-2"]);
});

test("a volume attached while the delete runs changes nothing of what was pressed", async ({ page }) => {
  const state = await serve(page, { web2Waits: true });
  const dialog = await openListDelete(page, ["web-1", "web-2"]);
  await dialog.getByRole("checkbox", { name: "붙은 볼륨 3개도 삭제" }).check();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect.poll(() => state.web2Held).toBe(true);
  state.volumes.push({ id: "p-new", projectId: "p", name: "web-2-new", sizeBytes: GiB, vmId: "p-web-2", status: "InUse", devicePath: "/dev/sdc", createdAt });
  await readVolumesAgain(page, state);
  // What is shown stays what was pressed.
  await expect(dialog.getByRole("checkbox", { name: "붙은 볼륨 3개도 삭제" })).toBeChecked();
  await expect(dialog.getByText("web-2-new")).toHaveCount(0);
  await expect(dialog.getByText("볼륨과 그 안의 데이터도 지웁니다. 되돌릴 수 없습니다. 볼륨의 스냅샷은 남습니다.")).toBeVisible();
  state.release();
  await expect.poll(() => state.calls.length).toBe(3);
  expect(state.calls.sort()).toEqual(["DELETE vms/p-web-1 volumes=p-data,p-logs", "DELETE vms/p-web-2 volumes=p-shared", "DELETE vms/p-web-2 volumes=p-shared"]);
});

function rootSnapshot(id: string, vmId: string) {
  return { id, projectId: "p", name: id, source: "rootdisk", volumeId: "", volumeName: "", vmId, vmName: vmId.replace("p-", ""), sizeBytes: 20 * GiB,
    status: "Ready", createdAt };
}

test("deleting VMs says how many of their root disk snapshots stay", async ({ page }) => {
  const state = await serve(page);
  state.snapshots = [rootSnapshot("s1", "p-web-1"), rootSnapshot("s2", "p-web-1"), rootSnapshot("s3", "p-web-2"), rootSnapshot("s4", "p-web-3"),
    { ...rootSnapshot("s5", "p-web-1"), source: "volume", vmId: undefined, volumeId: "p-data" }];
  const dialog = await openListDelete(page, ["web-1", "web-2"]);
  await expect(dialog.getByText("루트 디스크 스냅샷 3개는 남습니다.")).toBeVisible();
});

test("without root disk snapshots nothing is said of them; when they cannot be read, that any stay", async ({ page }) => {
  const state = await serve(page);
  state.snapshots = [rootSnapshot("s4", "p-web-3")];
  let dialog = await openListDelete(page, ["web-1"]);
  await expect(dialog.getByText("붙은 볼륨 2개는 남습니다.")).toBeVisible();
  await expect(dialog.getByText(/스냅샷 \d+개는 남습니다/)).toHaveCount(0);
  state.snapshotsFail = true;
  await page.reload();
  dialog = await openListDelete(page, ["web-1"]);
  await expect(dialog.getByText("붙은 볼륨 2개는 남습니다.")).toBeVisible();
  await expect(dialog.getByText("스냅샷 목록을 불러오지 못했습니다. 이 가상 머신에서 만든 루트 디스크 스냅샷이 있으면 그대로 남습니다.")).toBeVisible();
  await expect(dialog.getByText(/스냅샷 \d+개는 남습니다/)).toHaveCount(0);
});

test("the detail screen's delete says it too", async ({ page }) => {
  const state = await serve(page);
  state.snapshots = [rootSnapshot("s1", "p-web-1")];
  await page.goto("/projects/p/vms/p-web-1");
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await expect(page.getByRole("dialog").getByText("루트 디스크 스냅샷 1개는 남습니다.")).toBeVisible();
});
