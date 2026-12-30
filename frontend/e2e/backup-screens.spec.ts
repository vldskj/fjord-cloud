import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import { messages } from "../src/i18n";
import { shot } from "./shot";

// The backup screens with the API answered here: the list and its warnings, taking a backup, cancelling one, what
// cannot be deleted while the store is unknown, a volume being filled from a backup, and the admins' store card.
// That a backup really copies a disk is tested by backend/e2e.
const GiB = 1024 ** 3;
const at = "2026-12-28T05:20:00Z";

type Store = { known: boolean; storage: "same" | "other" | "unknown"; stuck?: boolean; stuckSince?: string };

async function serve(page: Page, options: { store?: Store; backups?: boolean; role?: "admin" | "user" } = {}) {
  const state = {
    store: options.store ?? { known: true, storage: "same" as const },
    calls: [] as string[],
    bodies: [] as unknown[],
    backups: [
      { id: "b-run", projectId: "p", name: "web-0601", kind: "volume", sourceId: "p-web", sourceName: "web", sizeBytes: 30 * GiB, progressBytes: 12.6 * GiB, status: "Running", createdAt: at },
      { id: "b-wait", projectId: "p", name: "data-0601", kind: "volume", sourceId: "p-data", sourceName: "data", sizeBytes: 100 * GiB, status: "Queued", createdAt: at },
      { id: "b-ready", projectId: "p", name: "before-upgrade", kind: "volume", sourceId: "p-gone", sourceName: "db", sizeBytes: 50 * GiB, storedBytes: 6.2 * GiB,
        status: "Ready", storeState: "present", createdAt: "2026-12-20T05:31:00Z", startedAt: "2026-12-20T05:31:00Z", finishedAt: "2026-12-20T07:03:00Z" },
      { id: "b-missing", projectId: "p", name: "web-1201", kind: "volume", sourceId: "p-web", sourceName: "web", sizeBytes: 30 * GiB, storedBytes: GiB,
        status: "Ready", storeState: "missing", createdAt: "2026-12-01T00:00:00Z" },
    ] as Array<Record<string, unknown>>,
  };
  const volumes = [
    { id: "p-data", projectId: "p", name: "data", sizeBytes: 100 * GiB, status: "Available", createdAt: at },
    { id: "p-free", projectId: "p", name: "logs", sizeBytes: 20 * GiB, status: "Available", createdAt: at },
    { id: "p-web", projectId: "p", name: "web", sizeBytes: 30 * GiB, status: "InUse", vmId: "p-vm", createdAt: at },
    { id: "p-restored", projectId: "p", name: "db-restore", sizeBytes: 50 * GiB, status: "Restoring", sourceBackupId: "b-ready", restoreState: "Queued", createdAt: at },
    { id: "p-held", projectId: "p", name: "db-held", sizeBytes: 50 * GiB, status: "Held", sourceBackupId: "b-ready", restoreState: "Held",
      statusMessage: "the volume already holds data, so nothing was written", restoreReason: "DISK_HAS_DATA", createdAt: at },
    { id: "p-held-used", projectId: "p", name: "db-held-used", sizeBytes: 50 * GiB, status: "InUse", sourceBackupId: "b-ready", restoreState: "Held",
      restoreError: "its disk was found attached before it was filled", restoreReason: "DISK_ATTACHED", createdAt: at },
  ];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const method = request.method();
    const reply = (data: unknown, code = 200) => route.fulfill({ status: code, json: { data } });
    if (method !== "GET") {
      state.calls.push(`${method} ${path}`);
      state.bodies.push(request.postDataJSON());
      if (method === "DELETE" && path === "backups/b-wait") {
        state.backups = state.backups.filter((b) => b.id !== "b-wait");
        return route.fulfill({ status: 204 });
      }
      if (method === "POST" && path === "backups") {
        return reply({ ...state.backups[1], id: "b-new", name: "x" }, 201);
      }
      return route.fulfill({ status: 202 });
    }
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, backups: options.backups ?? true } });
    }
    if (path === "/auth/me") {
      return reply({ id: "minji", displayName: "김민지", role: options.role ?? "user", mustChangePassword: false });
    }
    if (path === "/projects") {
      return reply([{ id: "p", name: "Platform" }]);
    }
    if (path === "backups") {
      return route.fulfill({ json: { data: state.backups, store: state.store } });
    }
    if (path.startsWith("backups/")) {
      const backup = state.backups.find((b) => b.id === path.split("/")[1]);
      if (!backup) {
        return route.fulfill({ status: 404, json: { error: { code: "BACKUP_NOT_FOUND", message: "backup was not found" } } });
      }
      return route.fulfill({ json: { data: backup, volumes: volumes.filter((v) => v.sourceBackupId === backup.id) } });
    }
    if (path === "volumes") {
      return reply(volumes);
    }
    if (path.endsWith("/backup-estimate")) {
      return reply({ seconds: 3720 });
    }
    if (path.startsWith("volumes/")) {
      return reply(volumes.find((v) => v.id === path.split("/")[1]));
    }
    if (path === "/admin/backup-store") {
      return reply({ ...state.store, checkedAt: at, freeBytes: 120 * GiB, totalBytes: 500 * GiB, readMiBps: 40, waiting: 3 });
    }
    if (path === "/preflight") {
      return reply({ status: "ok", checks: [] });
    }
    return reply([]);
  });
  return state;
}

test("the list shows each backup's state and warns that the store shares the disks' storage", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/backups");
  await expect(page.getByRole("heading", { name: /백업/ })).toBeVisible();
  await expect(page.getByText("백업이 볼륨 디스크와 같은 저장소에 있습니다. 저장소가 고장 나면 함께 잃습니다.")).toBeVisible();
  const row = (name: string) => page.getByRole("row").filter({ has: page.getByRole("link", { name, exact: true }) });
  await expect(row("web-0601")).toContainText("만드는 중 42%");
  await expect(row("data-0601")).toContainText("기다리는 중");
  await expect(row("before-upgrade")).toContainText("사용 가능");
  await expect(row("before-upgrade")).toContainText("볼륨 db (삭제됨)");
  await expect(row("before-upgrade")).toContainText("6.2 GiB");
  await expect(row("web-1201")).toContainText("저장소에 없음");
  await expect(row("web-0601").getByRole("link", { name: "볼륨 web" })).toHaveAttribute("href", "/projects/p/volumes/p-web");
});

test("a backup is taken of a detached volume, after being told how long the volume is held", async ({ page }) => {
  const state = await serve(page, { store: { known: true, storage: "other" } });
  await page.goto("/projects/p/backups");
  await expect(page.getByText("같은 저장소에 있습니다")).toHaveCount(0);
  await page.getByRole("button", { name: "백업 만들기" }).click();
  const dialog = page.getByRole("dialog");
  const volume = dialog.getByRole("combobox", { name: "볼륨" });
  // Only detached, available volumes are offered.
  await expect(volume.locator("option")).toHaveText(["data · 100 GiB", "logs · 20 GiB"]);
  await expect(dialog.getByText("앞에 2개가 기다립니다")).toBeVisible();
  await expect(dialog.getByText("약 1시간 2분 걸립니다. 그동안 이 볼륨을 붙이거나 지울 수 없습니다.")).toBeVisible();
  await volume.selectOption("p-free");
  await dialog.getByLabel("이름").fill("logs-before");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST backups"]);
  expect(state.bodies[0]).toEqual({ name: "logs-before", volumeId: "p-free" });
});

test("a waiting backup is cancelled from its page", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/backups/b-wait");
  await expect(page.getByRole("button", { name: "이 백업으로 볼륨 만들기" })).toHaveCount(0);
  // The same-storage warning is the list's.
  await expect(page.getByText("같은 저장소에 있습니다")).toHaveCount(0);
  await page.getByRole("button", { name: "백업 취소" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("백업을 취소합니다. 만들던 파일은 지웁니다.")).toBeVisible();
  await dialog.getByRole("button", { name: "백업 취소" }).click();
  await expect.poll(() => state.calls).toEqual(["DELETE backups/b-wait"]);
  await expect(page).toHaveURL(/\/projects\/p\/backups$/);
});

test("while the store is unknown no backup is taken and ready ones are kept", async ({ page }) => {
  const state = await serve(page, { store: { known: false, storage: "unknown" } });
  await page.goto("/projects/p/backups");
  await expect(page.getByText("백업 저장소를 확인하지 못했습니다. 지금은 백업을 만들거나 사용 가능한 백업을 지울 수 없습니다.")).toBeVisible();
  await expect(page.getByRole("button", { name: "백업 만들기" })).toBeDisabled();
  for (const name of ["before-upgrade", "web-1201", "data-0601"]) {
    await page.getByRole("checkbox", { name: new RegExp(name) }).check();
  }
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  // Ready ones are skipped: one has a volume being made from it, and the store cannot be read. The waiting one is only
  // a row and goes.
  await expect(dialog.getByRole("listitem").filter({ hasText: "before-upgrade" })).toContainText("이 백업으로 볼륨을 만드는 중");
  await expect(dialog.getByRole("listitem").filter({ hasText: "web-1201" })).toContainText("백업 저장소를 확인하지 못했습니다");
  await dialog.getByRole("button", { name: /삭제/ }).click();
  await expect.poll(() => state.calls).toEqual(["DELETE backups/b-wait"]);
});

test("a backup the store no longer has is deleted once the store is known", async ({ page }) => {
  const state = await serve(page, { store: { known: true, storage: "other" } });
  await page.goto("/projects/p/backups/b-missing");
  await expect(page.getByText("저장소에 없음").first()).toBeVisible();
  await expect(page.getByRole("button", { name: "이 백업으로 볼륨 만들기" })).toBeDisabled();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "삭제" }).click();
  await expect.poll(() => state.calls).toEqual(["DELETE backups/b-missing"]);
});

test("a ready backup cannot be deleted from its page while the store is unknown", async ({ page }) => {
  await serve(page, { store: { known: false, storage: "unknown" } });
  await page.goto("/projects/p/backups/b-missing");
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
});

test("a volume being filled from a backup cannot be used, and its filling can be cancelled", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/volumes/p-restored");
  await expect(page.getByText("복원 중").first()).toBeVisible();
  await expect(page.getByRole("button", { name: "가상 머신에 붙이기" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
  await expect(page.getByRole("link", { name: "b-ready" })).toHaveAttribute("href", "/projects/p/backups/b-ready");
  await page.getByRole("button", { name: "복원 취소" }).click();
  await expect(page.getByRole("dialog")).toContainText("디스크도 지워집니다");
  expect(state.calls).toEqual([]);
  await page.getByRole("dialog").getByRole("button", { name: "복원 취소" }).click();
  await expect.poll(() => state.calls).toEqual(["POST volumes/p-restored/restore/cancel"]);
});

test("a volume's page takes a backup of it and lists its backups", async ({ page }) => {
  const state = await serve(page);
  state.backups[1].status = "Ready"; // the API takes one backup of a volume at a time
  await page.goto("/projects/p/volumes/p-data");
  await expect(page.getByRole("link", { name: "data-0601" })).toBeVisible();
  await page.getByRole("button", { name: "백업 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("data · 100 GiB")).toBeVisible();
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST backups"]);
  expect(state.bodies[0]).toMatchObject({ volumeId: "p-data" });
});

test("an attached volume tells why it cannot be backed up", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/volumes/p-web");
  await expect(page.getByRole("button", { name: "백업 만들기" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "백업 만들기" })).toHaveAttribute("title", "가상 머신에서 분리하세요");
});

test("without a backup store the menu shows backups as planned", async ({ page }) => {
  await serve(page, { backups: false });
  await page.goto("/projects/p/volumes");
  await expect(page.getByRole("link", { name: "백업" })).toHaveCount(0);
  await expect(page.getByText("백업", { exact: true }).first()).toBeVisible();
});

test("admins see the store and whether its work is stuck", async ({ page }) => {
  await serve(page, { role: "admin", store: { known: true, storage: "same", stuck: true, stuckSince: at } });
  await page.goto("/admin/cluster");
  const card = page.locator(".card").filter({ hasText: "백업 저장소" });
  await expect(card).toContainText("볼륨 디스크와 같은 저장소");
  await expect(card).toContainText("연결됨");
  await expect(card).toContainText("120 GiB / 500 GiB");
  await expect(card).toContainText("부터 멈춤");
  await expect(card).toContainText("40 MiB/s");
  await expect(card.getByText("3개")).toBeVisible();
});

test("a volume that may hold other data is kept until its owner keeps it as it is or deletes it", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/projects/p/volumes/p-held");
  await expect(page.getByText("확인 필요").first()).toBeVisible();
  await expect(page.getByRole("status").filter({ hasText: "백업과 다른 데이터가 있거나 일부만 채워졌을 수 있습니다" })).toContainText("디스크에 이미 데이터가 있어 아무것도 쓰지 않았습니다");
  await expect(page.getByText("nothing was written")).toHaveCount(0); // the API's own sentence is for admins
  await expect(page.getByRole("button", { name: "가상 머신에 붙이기" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "복원 취소" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeEnabled();
  await page.getByRole("button", { name: "그대로 쓰기" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "그대로 쓰기" }).click();
  await expect.poll(() => state.calls).toEqual(["POST volumes/p-held/restore/accept"]);
});

test("a backup names the volumes made from it that keep it from being deleted", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/backups/b-ready");
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
  await expect(page.getByText(/db-restore, db-held, db-held-used/)).toBeVisible();
});

test("a failed backup cannot be deleted while the store is unknown", async ({ page }) => {
  const state = await serve(page, { store: { known: false, storage: "unknown" } });
  state.backups.push({ id: "b-failed", projectId: "p", name: "web-0501", kind: "volume", sourceId: "p-web", sourceName: "web",
    sizeBytes: 30 * GiB, status: "Failed", statusMessage: "the mover failed", createdAt: at });
  await page.goto("/projects/p/backups/b-failed");
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
});

test("a held volume whose disk is in use still says it needs a look, and is not deleted", async ({ page }) => {
  await serve(page);
  await page.goto("/projects/p/volumes/p-held-used");
  await expect(page.getByRole("status").filter({ hasText: "백업과 다른 데이터가 있거나 일부만 채워졌을 수 있습니다" })).toContainText("채우기 전에 볼륨이 이미 붙어 있었습니다");
  await expect(page.getByRole("button", { name: "그대로 쓰기" })).toBeVisible();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
});

test("a failed backup says why in a phrase, and in the API's own words to admins only", async ({ page }) => {
  const failed = { id: "b-failed", projectId: "p", name: "web-0501", kind: "volume", sourceId: "p-web", sourceName: "web", sizeBytes: 30 * GiB, status: "Failed", createdAt: at };
  const own = "no progress for 10m0s; its pod did not start (CreateContainerConfigError)";
  for (const role of ["user", "admin"] as const) {
    await page.unrouteAll();
    const state = await serve(page, { role });
    state.backups.push({ ...failed, statusMessage: own, statusReason: "POD_NOT_STARTED" }, { ...failed, id: "b-odd", name: "web-0502", statusMessage: "odd words", statusReason: "NEW_CODE" });
    await page.goto("/projects/p/backups/b-failed");
    const alert = page.getByRole("alert").filter({ hasText: "백업 작업에 실패했습니다" });
    await expect(alert).toContainText("작업을 시작하지 못했습니다");
    await expect(page.getByText(own)).toHaveCount(role === "admin" ? 1 : 0);
    await shot(page, `backup-failed-${role}`);
    // One without a phrase says only that it failed.
    await page.goto("/projects/p/backups/b-odd");
    await expect(alert).toBeVisible();
    await expect(page.getByText("odd words")).toHaveCount(role === "admin" ? 1 : 0);
    await expect(page.getByText("NEW_CODE")).toHaveCount(0);
  }
});

test("a volume whose restore failed says why once", async ({ page }) => {
  await serve(page);
  await page.route("**/api/v1/projects/p/volumes/p-free", (route) => route.fulfill({ json: { data: { id: "p-free", projectId: "p", name: "logs", sizeBytes: 20 * GiB, status: "Failed",
    statusMessage: "could not be made from its backup: x", restoreError: "x", restoreState: "Failed", restoreReason: "CHECKSUM", sourceBackupId: "b-ready", createdAt: at } } }));
  await page.goto("/projects/p/volumes/p-free");
  await expect(page.getByRole("alert")).toHaveText("백업으로 채우지 못했습니다백업 파일이 손상되었습니다");
  await expect(page.getByText(/could not be made/)).toHaveCount(0);
});

test("a held volume on its way off a VM says what still has it, and why it is held only once", async ({ page }) => {
  await serve(page);
  const held = { id: "p-free", projectId: "p", name: "logs", sizeBytes: 20 * GiB, status: "Detaching", statusMessage: "virtual machine p-vm still has it",
    restoreError: "its disk was found attached before it was filled", restoreReason: "DISK_ATTACHED" as string | undefined, restoreState: "Held", sourceBackupId: "b-ready", createdAt: at };
  await page.route("**/api/v1/projects/p/volumes/p-free", (route) => route.fulfill({ json: { data: held } }));
  await page.goto("/projects/p/volumes/p-free");
  await expect(page.getByText("p-vm")).toBeVisible();
  await expect(page.getByText("채우기 전에 볼륨이 이미 붙어 있었습니다")).toHaveCount(1);
  // Nor is there a box with nothing in it when the reason has no code.
  held.restoreReason = undefined;
  await page.reload();
  await expect(page.getByText("p-vm")).toBeVisible();
  await expect(page.locator(".alert").filter({ hasNotText: /./ })).toHaveCount(0);
});

test("a backup that could not be deleted says so and why", async ({ page }) => {
  const state = await serve(page, { role: "admin" });
  const stuck = { id: "b-stuck", projectId: "p", name: "web-0503", kind: "volume", sourceId: "p-web", sourceName: "web", sizeBytes: 30 * GiB, status: "Deleting", createdAt: at,
    statusMessage: "the mover failed" as string | undefined, statusReason: "MOVER_FAILED" as string | undefined };
  state.backups.push(stuck);
  await page.goto("/projects/p/backups/b-stuck");
  const alert = page.getByRole("alert").filter({ hasText: "백업을 삭제하지 못했습니다" });
  await expect(alert).toContainText("작업 중에 오류가 났습니다");
  await expect(alert).toContainText("the mover failed");
  // One that is just being deleted has nothing to tell.
  stuck.statusMessage = stuck.statusReason = undefined;
  await page.reload();
  await expect(page.getByRole("heading", { name: "web-0503" })).toBeVisible();
  await expect(alert).toHaveCount(0);
});

test("every code the API gives for a failure has a phrase", () => {
  const source = readFileSync(new URL("../../backend/internal/store/reason.go", import.meta.url), "utf8");
  const codes = [...source.matchAll(/\{"([A-Z_]+)", \[\]string|return "([A-Z_]+)"/g)].map((m) => m[1] ?? m[2]);
  expect(codes.length).toBeGreaterThan(20);
  for (const language of ["ko", "en"] as const) {
    expect(codes.filter((code) => !(`why${code}` in messages[language]))).toEqual([]);
  }
});
