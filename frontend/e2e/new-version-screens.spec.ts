import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// Files of the console that are gone, as they are for a page from before a new version.
const createdAt = "2026-12-28T00:00:00Z";
const vm = {
  id: "p-web", projectId: "p", name: "web", status: "Running", imageId: "i", machineTypeId: "small", cpu: 1, memoryBytes: 2 ** 30,
  rootDiskBytes: 2 ** 31, volumes: [], createdAt,
};
const message = "화면을 불러오지 못했습니다. 새 버전이 배포되었을 수 있습니다";

// open serves the console without the files that gone names, until they are back.
async function open(page: Page, path: string, gone: RegExp, language = "ko") {
  const files = { gone: true, asked: 0 };
  await page.addInitScript((language) => window.localStorage.setItem("fjord-language", language), language);
  await page.route("**/assets/**", (route) => {
    if (files.gone && gone.test(route.request().url())) {
      files.asked++;
      return route.fulfill({ status: 404, contentType: "text/html", body: "gone" });
    }
    return route.continue();
  });
  await page.route("**/api/v1/**", (route) => {
    const at = new URL(route.request().url()).pathname.replace("/api/v1", "");
    const all: Record<string, unknown> = {
      "/auth/me": { id: "jun", displayName: "Jun", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "P", description: "", createdAt }],
      "/projects/p/vms": [vm],
      "/projects/p/vms/p-web": { virtualMachine: vm, runtimeStatus: "Running", consoleAvailable: true, failureReason: "", failureMessage: "", events: [], conditions: [] },
      "/projects/p/vms/p-web/console": { available: true, busy: false },
    };
    return at === "/health"
      ? route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, keyPairs: true } })
      : route.fulfill({ json: { data: all[at] ?? [] } });
  });
  await page.goto(path);
  return files;
}

for (const [language, text, again] of [
  ["ko", message, "새로 고침"],
  ["en", "The screen could not be loaded. A new version may have been deployed", "Reload"],
]) {
  test(`the page is not blank without the console's main file (${language})`, async ({ page }) => {
    const files = await open(page, "/projects/p/vms", /\/index-[^/]*\.js$/, language);
    await expect(page.getByRole("alert")).toHaveText(new RegExp(text));
    if (process.env.SHOTS) {
      await page.screenshot({ path: `${process.env.SHOTS}/new-version-${language}.png` });
    }
    files.gone = false;
    await page.getByRole("button", { name: again }).click();
    await expect(page.getByRole("row", { name: /web/ })).toBeVisible();
    await expect(page.getByText(text)).toHaveCount(0);
  });
}

test("a VM's screen says so when its file is gone", async ({ page }) => {
  const files = await open(page, "/projects/p/vms/p-web/console", /\/VMScreen-/);
  await page.getByText("화면", { exact: true }).click();
  await expect(page.getByRole("alert").filter({ hasText: message })).toBeVisible();
  expect(files.asked).toBeGreaterThan(0);
  await expect(page.getByRole("heading", { name: "web" })).toBeVisible(); // the rest of the page stays
  files.gone = false;
  await page.getByRole("alert").getByRole("button", { name: "새로 고침" }).click();
  await page.getByText("화면", { exact: true }).click();
  await expect(page.getByText(message)).toHaveCount(0);
});

test("a key that cannot be made for a file that is gone says so, and sends nothing", async ({ page }) => {
  const files = await open(page, "/projects/p/key-pairs", /\/ed25519-/);
  let sent = 0;
  page.on("request", (request) => (sent += request.method() === "POST" ? 1 : 0));
  await page.getByRole("button", { name: "키 페어 만들기" }).first().click();
  await page.getByRole("dialog").getByLabel("이름").fill("laptop");
  await page.getByRole("dialog").getByRole("button", { name: "만들기", exact: true }).click();
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText(message);
  expect(files.asked).toBeGreaterThan(0);
  expect(sent).toBe(0);
  await expect(page.getByRole("dialog").getByRole("button", { name: "새로 고침" })).toBeVisible();
});
