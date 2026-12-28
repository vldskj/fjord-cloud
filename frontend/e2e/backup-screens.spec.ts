import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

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
      statusMessage: "the volume already holds data, so nothing was written", createdAt: at },
    { id: "p-held-used", projectId: "p", name: "db-held-used", sizeBytes: 50 * GiB, status: "InUse", sourceBackupId: "b-ready", restoreState: "Held",
      restoreError: "its disk was found attached before it was filled", createdAt: at },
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
  await expect(page.getByRole("status").filter({ hasText: "백업과 다른 데이터가 있거나 일부만 채워졌을 수 있습니다" })).toContainText("nothing was written");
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
  await expect(page.getByRole("status").filter({ hasText: "백업과 다른 데이터가 있거나 일부만 채워졌을 수 있습니다" })).toContainText("found attached");
  await expect(page.getByRole("button", { name: "그대로 쓰기" })).toBeVisible();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
});
