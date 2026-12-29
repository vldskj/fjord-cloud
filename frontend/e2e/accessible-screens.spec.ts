import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { shot } from "./shot";

// Screens that no other test looks at with shot, and what a keyboard can do in a narrow window. The API is answered here.
const GiB = 1024 ** 3;
const createdAt = "2026-12-28T00:00:00Z";
const project = { id: "p", name: "Platform", description: "", createdAt };
const vm = {
  id: "p-web", projectId: "p", name: "web", status: "Running", imageId: "i", machineTypeId: "small", cpu: 1, memoryBytes: 2 * GiB, rootDiskBytes: 2 * GiB, volumes: [],
  networkId: "n", networkName: "main", subnetId: "s", subnetName: "a", createdAt,
};
const image = { id: "i", projectId: "", name: "ubuntu-22", status: "Ready", format: "qcow2", osType: "linux", virtualSizeBytes: 2 * GiB, createdAt };

async function open(page: Page, path: string, role: "admin" | "user" | null = "admin") {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const at = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (at === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, keyPairs: true, loadBalancers: true, containers: true, securityGroups: true } });
    }
    if (at === "/auth/me" && !role) {
      return route.fulfill({ status: 401, json: { error: { code: "UNAUTHENTICATED", message: "no" } } });
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "me", displayName: "나", role, mustChangePassword: false },
      "/projects": [project],
      "/preflight": { status: "OK", checks: [{ name: "hosts", status: "OK", message: "Hosts that can run VMs: 2 of 4" }] },
      "/projects/p/vms": [vm, { ...vm, id: "p-db", name: "db", status: "Stopped" }],
      "/projects/p/volumes": [{ id: "v", projectId: "p", name: "data", sizeBytes: 10 * GiB, status: "Available", createdAt }],
      "/projects/p/images": [image],
      "/admin/images": [image],
    };
    return route.fulfill({ json: { data: all[at] ?? [] } });
  });
  await page.goto(path);
}

const screens = [
  ["login", "/login", null],
  ["vms", "/projects/p/vms", "user"],
  ["volumes", "/projects/p/volumes", "user"],
  ["images", "/projects/p/images", "user"],
  ["vpc-new", "/projects/p/vpcs/new", "user"],
  ["lb-new", "/projects/p/load-balancers/new", "user"],
  ["groups", "/projects/p/security-groups", "user"],
  ["machine-types", "/admin/machine-types", "admin"],
  ["public-images", "/admin/images", "admin"],
  ["not-found", "/projects/p/nowhere", "user"],
] as const;

for (const [name, path, role] of screens) {
  for (const width of [1440, 400]) {
    test(`${name} has nothing in the way at ${width} px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      await open(page, path, role);
      await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
      await expect(page.locator(".spinner")).toHaveCount(0);
      await shot(page, `accessible-${name}-${width}`);
    });
  }
}

test("the dialog of a new volume has nothing in the way", async ({ page }) => {
  await open(page, "/projects/p/volumes", "user");
  await page.getByRole("button", { name: "볼륨 만들기" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  await shot(page, "accessible-volume-new");
});

test("a table that is too wide takes the focus and moves with the arrow keys", async ({ page }) => {
  await open(page, "/admin/cluster");
  const table = page.locator(".table-wrap").filter({ hasText: "가상 머신 실행" });
  await expect(table).toBeVisible();
  await expect(table).not.toHaveAttribute("tabindex"); // it fits, so it is no stop on the way
  await page.setViewportSize({ width: 400, height: 900 });
  const group = page.getByRole("group", { name: "호스트 (0)" });
  await expect(group).toHaveAttribute("tabindex", "0");
  await group.focus();
  await page.keyboard.press("ArrowRight", { delay: 100 }); // webkit does not move for a key that is let go at once
  await expect.poll(() => group.evaluate((element) => element.scrollLeft)).toBeGreaterThan(0);
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(table).not.toHaveAttribute("tabindex");
});

// What has the focus, by its label; "outside" when it is not in a dialog.
const focused = (page: Page) => page.evaluate(() => {
  const at = document.activeElement as HTMLInputElement;
  return !at.closest('[role="dialog"]') ? "outside" : at.getAttribute("aria-label") || (at.labels?.[0] ?? at).textContent;
});

test("Tab goes round inside a dialog, both ways, and leaves it with the dialog", async ({ page }) => {
  await open(page, "/projects/p/volumes", "user");
  const opener = page.getByRole("button", { name: "볼륨 만들기" });
  await opener.focus(); // Safari gives a button that is clicked no focus to come back to
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog");
  const close = dialog.getByRole("button", { name: "close" });
  const last = dialog.getByRole("button", { name: "만들기" });
  await expect(last).toBeDisabled(); // no stop on the way until there is a name
  await dialog.getByLabel("이름").fill("data-2");
  await last.focus();
  await page.keyboard.press("Tab");
  await expect(close).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(last).toBeFocused();
  // The same way in every browser, and back; what is behind the dialog is never on it.
  await page.keyboard.press("Tab");
  const way = [await focused(page)];
  for (let i = 0; i < 5; i++) {
    await page.keyboard.press("Tab");
    way.push(await focused(page));
  }
  expect(way).toEqual(["close", "이름", "크기 (GiB)", "붙일 가상 머신", "취소", "만들기"]);
  await page.keyboard.press("Tab");
  await expect(close).toBeFocused();
  for (const name of way.slice().reverse()) {
    await page.keyboard.press("Shift+Tab");
    expect(await focused(page)).toBe(name);
  }
  // From the dialog itself, where a click on its text puts the focus, and from nowhere.
  await dialog.evaluate((element) => element.focus());
  await page.keyboard.press("Shift+Tab");
  await expect(last).toBeFocused();
  await page.evaluate(() => (document.activeElement as HTMLElement).blur());
  await page.keyboard.press("Tab");
  await expect(close).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(opener).toBeFocused();
});

test("Esc is for the dialog on top only", async ({ page }) => {
  await open(page, "/projects/p/volumes", "user");
  await page.getByRole("button", { name: "볼륨 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("이름").fill("data-2");
  await page.evaluate(() => document.body.insertAdjacentHTML("beforeend", '<div id="over" role="dialog" aria-modal="true" aria-label="over"></div>'));
  await page.keyboard.press("Escape");
  await page.waitForTimeout(200); // time for it to go
  await expect(dialog).toHaveCount(2);
  await page.evaluate(() => document.getElementById("over")!.remove());
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
});

test("in a dialog Tab stops once at radio buttons, and passes what takes no focus", async ({ page }) => {
  await open(page, "/projects/p/volumes", "user");
  await page.getByRole("button", { name: "볼륨 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.locator(".modal-body").evaluate((body) => {
    const radios = (name: string, ...more: string[]) => more.map((m, i) => `<input type="radio" name="${name}" aria-label="${name} ${i + 1}" ${m}>`).join("");
    body.innerHTML = `${radios("none", "disabled", "", "", "")}${radios("chosen", "", "checked", "")}${radios("chosen-off", "", "", "checked disabled")}
      <details><summary aria-label="more">more</summary><button aria-label="in closed details">x</button></details>
      <button style="visibility: hidden" aria-label="hidden">x</button><div inert><button aria-label="inert">x</button></div>
      <button aria-label="end">x</button>`;
  });
  const close = dialog.getByRole("button", { name: "close" });
  const go = async (key: string, times: number) => {
    const way = [];
    for (let i = 0; i < times; i++) {
      await page.keyboard.press(key);
      way.push(await focused(page));
    }
    return way;
  };
  await close.focus();
  expect(await go("Tab", 7)).toEqual(["none 2", "chosen 2", "chosen-off 1", "more", "end", "취소", "close"]);
  expect(await go("Shift+Tab", 7)).toEqual(["취소", "end", "more", "chosen-off 2", "chosen 2", "none 4", "close"]);
  // A key that an input method still uses is left alone.
  await close.focus();
  const taken = await close.evaluate((element) => !element.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", isComposing: true, bubbles: true, cancelable: true })));
  expect(taken).toBe(false);
  await expect(close).toBeFocused();
});
