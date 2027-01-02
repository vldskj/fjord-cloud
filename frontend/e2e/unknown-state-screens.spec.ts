import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { shot } from "./shot";

// What could not be read is not said to be fine, nor to be missing.
const at = "2026-12-31T00:00:00Z";
const GiB = 1024 ** 3;
const health = { status: "ok", vpcNetworking: true, containers: true, snapshots: true, keyPairs: true, backups: true };
const host = {
  name: "kvm1", status: "Ready", cores: 8, memoryBytes: 64 * GiB, freeMemoryBytes: 32 * GiB, heardAt: at, os: "Ubuntu", kubernetesVersion: "v1.37.2",
  load: { vms: 1, vcpus: 2, memoryBytes: 4 * GiB },
};
const storage = (state: string) => ({
  name: "main", kind: state === "unknown" ? "other" : "nfs", vmDisks: true, system: false, driver: "d", server: "", path: "", state, since: null,
  usage: state === "unknown" ? null : { at, usedBytes: 95 * GiB, totalBytes: 100 * GiB }, allocatedBytes: 0,
});

// serve answers everything but what is in fails; a path in waits gets no answer.
async function serve(page: Page, answers: Record<string, unknown> = {}, fails: string[] = [], waits: string[] = []) {
  const state = { fails: new Set(fails), waits: new Set(waits), asked: {} as Record<string, number> };
  await page.clock.install();
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    if (state.waits.has(path)) {
      return;
    }
    state.asked[path] = (state.asked[path] ?? 0) + 1;
    if (state.fails.has(path)) {
      return route.fulfill({ status: 503, json: { error: { code: "AWAY", message: "away" } } });
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "me", displayName: "나", role: "admin", mustChangePassword: false },
      "/projects": [{ id: "p", name: "Platform" }],
      "/preflight": { status: "OK", checks: [{ name: "hosts", status: "OK", message: "" }] },
      "/admin/hosts": [host],
      "/admin/storages": [storage("ok")],
      "/admin/backup-store": { known: true, storage: "other", stuck: false, checkedAt: at, waiting: 0 },
      ...answers,
    };
    if (path === "/health") {
      return route.fulfill({ json: health });
    }
    return route.fulfill({ json: path === "backups" ? { data: [], store: { known: true, storage: "other" } } : { data: all[path] ?? [] } });
  });
  // Goes on until path was asked for times more.
  const until = async (path: string, times: number, stepMs = 31_000) => {
    for (let i = 0; i < times; i++) {
      const before = state.asked[path] ?? 0;
      await page.clock.runFor(stepMs);
      await expect.poll(() => state.asked[path] ?? 0).toBeGreaterThan(before);
    }
  };
  return { ...state, until };
}

const apiBadge = (page: Page) => page.locator(".topbar-right .badge").filter({ hasText: "API" });
const title = (page: Page) => page.locator(".page-header .badge");

test("the API is said to be gone after three misses in a row over a minute, and not in a short break", async ({ page }) => {
  const api = await serve(page);
  await page.goto("/projects/p");
  await expect(apiBadge(page)).toHaveText("API 정상");
  // A restart: two misses, then it is back, and the count starts anew.
  api.fails.add("/health");
  await api.until("/health", 2);
  await expect(apiBadge(page)).toHaveText("API 정상");
  api.fails.delete("/health");
  await api.until("/health", 1);
  api.fails.add("/health");
  await api.until("/health", 2);
  await expect(apiBadge(page)).toHaveText("API 정상");
  await api.until("/health", 1);
  await expect(apiBadge(page)).toHaveText("API 연결 안 됨");
  api.fails.delete("/health");
  await api.until("/health", 1);
  await expect(apiBadge(page)).toHaveText("API 정상");
});

test("many quick misses are no long break", async ({ page }) => {
  const api = await serve(page);
  await page.goto("/projects/p");
  await expect(apiBadge(page)).toHaveText("API 정상");
  api.fails.add("/health");
  for (let i = 0; i < 4; i++) {
    const before = api.asked["/health"];
    await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange"))); // as coming back to the tab does
    await expect.poll(() => api.asked["/health"]).toBeGreaterThan(before);
  }
  await expect(apiBadge(page)).toHaveText("API 정상");
});

for (const path of ["/preflight", "/admin/hosts", "/admin/storages"]) {
  test(`the cluster is not said to be fine when ${path} was never read, nor when it is not read any more`, async ({ page }) => {
    const api = await serve(page, {}, [path]);
    await page.goto("/admin/cluster");
    await page.clock.runFor(5000); // one more try
    await expect(title(page)).toHaveText("확인 안 됨");
    api.fails.delete(path);
    await page.getByRole("button", { name: "다시 점검" }).click();
    await expect(title(page)).toHaveText("정상");
    api.fails.add(path);
    await page.getByRole("button", { name: "다시 점검" }).click();
    await page.clock.runFor(5000);
    await expect(title(page)).toHaveText("확인 안 됨");
  });
}

test("an error of the cluster goes before what is not known, and a storage that cannot tell changes nothing", async ({ page }) => {
  await serve(page, { "/admin/storages": [storage("veryLow")] }, ["/admin/hosts"]);
  await page.goto("/admin/cluster");
  await page.clock.runFor(5000);
  await expect(title(page)).toHaveText("오류");
  await page.unrouteAll();
  await serve(page, { "/preflight": { status: "Failed", checks: [] } }, ["/admin/storages"]);
  await page.goto("/admin/cluster");
  await page.clock.runFor(5000);
  await expect(title(page)).toHaveText("실패");
  await page.unrouteAll();
  await serve(page, { "/admin/storages": [storage("unknown")] });
  await page.goto("/admin/cluster");
  await expect(title(page)).toHaveText("정상");
});

test("the backup store's card says when it is not read any more", async ({ page }) => {
  const api = await serve(page);
  await page.goto("/admin/cluster");
  const card = page.locator(".card").filter({ has: page.getByRole("heading", { name: "백업 저장소" }) });
  await expect(card).toContainText("연결됨");
  await expect(card.getByRole("alert")).toHaveCount(0);
  api.fails.add("/admin/backup-store");
  await api.until("/admin/backup-store", 2);
  await expect(card.getByRole("alert")).toContainText("최신 상태를 불러오지 못했습니다");
  await expect(card).toContainText("연결됨");
  await shot(page, "backup-store-stale");
});

for (const [how, fails, waits] of [["before the API answers", [], ["/health"]], ["when it cannot be read", ["/health"], []]] as const) {
  test(`key pairs and backups are not said to be planned or missing ${how}`, async ({ page }) => {
    await serve(page, {}, [...fails], [...waits]);
    await page.goto("/projects/p");
    const menu = page.getByRole("navigation");
    await expect(menu.getByRole("link", { name: "스냅샷" })).toBeVisible();
    await expect(menu.getByText("예정")).toHaveCount(0);
    await menu.getByRole("link", { name: "키 페어" }).click();
    await expect(page.getByRole("heading", { name: /내 키 페어/ })).toBeVisible();
    await expect(page.getByText("키 페어가 없습니다")).toHaveCount(fails.length); // read, and none, when it asks for them itself
    await menu.getByRole("link", { name: "백업" }).click();
    await expect(page.getByRole("heading", { name: /^백업/ })).toBeVisible();
    await expect(page.getByText("백업 저장소가 없습니다")).toHaveCount(0);
  });
}

test("where backups are off the menu says so as before", async ({ page }) => {
  await serve(page);
  await page.route("**/api/v1/health", (route) => route.fulfill({ json: { ...health, backups: false } }));
  await page.goto("/projects/p");
  await expect(page.getByRole("navigation").locator(".nav-item-planned")).toHaveText(["백업예정"]);
});
