import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The VM's own CD-ROM drive on its disks tab, with the API answered here. That the ISO really goes in is tested on the
// cluster.
const createdAt = "2026-12-28T05:20:00Z";
const GiB = 1024 ** 3;

const vm = { id: "p-web", projectId: "p", name: "web", imageId: "p-ubuntu", machineTypeId: "small", subnetId: "", status: "Running", createdAt,
  cpu: 1, memoryBytes: GiB, rootDiskBytes: 20 * GiB, osType: "linux", firmware: "bios", installIsoAttached: false };

function iso(id: string, name: string, scope: "project" | "public", status = "Ready", minRootDiskBytes = 700 * 1024 ** 2) {
  return { id, projectId: scope === "project" ? "p" : "", name, scope, status, format: "iso", minRootDiskBytes, osType: "linux", firmware: "bios", createdAt };
}

type Media = { drive: boolean; imageId?: string; status: string; message?: string };

async function serve(page: Page, media: Media, options: { stopped?: boolean; quota?: boolean } = {}) {
  const state = { calls: [] as string[], media };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}${request.postData() ? ` ${request.postData()}` : ""}`);
      return route.fulfill({ status: 202 });
    }
    switch (path) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true } });
      case "/auth/me":
        return reply({ id: "minji", displayName: "김민지", role: "user", mustChangePassword: false });
      case "/projects":
        return reply([{ id: "p", name: "Platform" }]);
      case "images":
        return reply([
          { id: "p-ubuntu", projectId: "p", name: "ubuntu", scope: "project", status: "Ready", format: "disk", osType: "linux", firmware: "bios", createdAt },
          iso("p-tools", "tools-2026.iso", "project"),
          iso("pub-virtio", "virtio-win.iso", "public"),
          iso("p-big", "dataset-q4.iso", "project", "Ready", 8 * GiB),
          iso("p-live", "ubuntu-live.iso", "project", "Importing"),
        ]);
      case "usage":
        return reply(options.quota ? { usage: { diskBytes: 498 * GiB }, quota: { diskBytes: 500 * GiB } } : { usage: {}, quota: null });
      case "vms/p-web": {
        const status = options.stopped ? "Stopped" : "Running";
        return reply({ virtualMachine: { ...vm, status }, runtimeStatus: status, failureReason: "", failureMessage: "", vmiPhase: options.stopped ? "" : "Running",
          vmiIp: "", nodeName: "", dataVolumePhase: "Succeeded", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", consoleAvailable: false, events: [],
          securityGroups: [], media: state.media });
      }
    }
    return reply([]);
  });
  await page.goto("/projects/p/vms/p-web/volumes");
  return state;
}

const row = (page: Page) => page.getByRole("row").filter({ has: page.getByText("CD-ROM", { exact: true }) });

test("an ISO goes into an empty drive of a running VM", async ({ page }) => {
  const state = await serve(page, { drive: true, status: "Empty" });
  await expect(row(page).getByText("비어 있음")).toBeVisible();
  await row(page).getByRole("button", { name: "ISO 넣기" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: "ISO 넣기" })).toBeVisible();
  await expect(dialog.getByRole("radio", { name: /ubuntu$/ })).toHaveCount(0);
  await expect(dialog.getByRole("radio", { name: /ubuntu-live\.iso/ })).toBeDisabled();
  await expect(dialog.getByText("1 GiB · 공용")).toBeVisible();
  await dialog.getByRole("button", { name: "close" }).focus();
  await page.keyboard.press("Tab");
  await expect(dialog.getByRole("radio", { name: /tools-2026\.iso/ })).toBeFocused();
  await page.keyboard.press("Tab"); // past the other ISOs at once
  await expect(dialog.getByRole("button", { name: "취소" })).toBeFocused();
  await dialog.getByRole("radio", { name: /tools-2026\.iso/ }).check();
  await dialog.getByRole("button", { name: "넣기" }).click();
  await expect.poll(() => state.calls).toEqual(['PUT vms/p-web/cdrom {"imageId":"p-tools"}']);
});

test("a drive with an ISO shows it and swaps or ejects it", async ({ page }) => {
  const state = await serve(page, { drive: true, imageId: "p-tools", status: "Inserted" });
  await expect(row(page).getByText("tools-2026.iso")).toBeVisible();
  await expect(row(page).getByText("들어 있음")).toBeVisible();
  await expect(row(page).getByText("1 GiB")).toBeVisible();
  await row(page).getByRole("button", { name: "바꾸기" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: "ISO 바꾸기" })).toBeVisible();
  await dialog.getByRole("radio", { name: /virtio-win\.iso/ }).check();
  await dialog.getByRole("button", { name: "바꾸기" }).click();
  await expect(dialog).toHaveCount(0);
  await row(page).getByRole("button", { name: "빼기" }).click();
  await expect.poll(() => state.calls).toEqual(['PUT vms/p-web/cdrom {"imageId":"pub-virtio"}', "DELETE vms/p-web/cdrom"]);
});

test("a running VM made before the drive is told to stop first", async ({ page }) => {
  await serve(page, { drive: false, status: "Empty" });
  await expect(row(page).getByText("드라이브 없음")).toBeVisible();
  const insert = row(page).getByRole("button", { name: "ISO 넣기" });
  await expect(insert).toBeDisabled();
  await expect(insert).toHaveAttribute("title", "가상 머신을 끈 뒤에 넣으세요");
});

test("a stopped VM made before the drive can take an ISO", async ({ page }) => {
  await serve(page, { drive: false, status: "Empty" }, { stopped: true });
  await expect(row(page).getByRole("button", { name: "ISO 넣기" })).toBeEnabled();
});

test("going over the disk limit is told before inserting, without locking the button", async ({ page }) => {
  await serve(page, { drive: true, status: "Empty" }, { quota: true });
  await row(page).getByRole("button", { name: "ISO 넣기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("radio", { name: /dataset-q4\.iso/ }).check();
  await expect(dialog.getByRole("alert").or(dialog.locator(".alert"))).toContainText("디스크");
  await expect(dialog.getByRole("button", { name: "넣기" })).toBeEnabled();
});

test("a failed insert says so and can be ejected", async ({ page }) => {
  await serve(page, { drive: true, imageId: "p-tools", status: "Failed", message: "clone failed: hunter2" });
  await expect(row(page).getByText("오류")).toBeVisible();
  await expect(row(page).getByText("ISO를 넣지 못했습니다")).toBeVisible();
  await expect(row(page)).not.toContainText("hunter2");
  await expect(row(page).getByRole("button", { name: "빼기" })).toBeVisible();
});

test("the image format reads ISO", async ({ page }) => {
  await serve(page, { drive: true, status: "Empty" });
  await page.goto("/projects/p/images");
  await expect(page.getByText("설치 ISO")).toHaveCount(0);
});
