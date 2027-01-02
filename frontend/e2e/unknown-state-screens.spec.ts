import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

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
