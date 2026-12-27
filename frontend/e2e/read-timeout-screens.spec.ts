import { expect, test } from "@playwright/test";
import type { Page, Route } from "@playwright/test";

// Reads the API does not answer. The clock is moved on instead of waited for.
const createdAt = "2026-12-28T00:00:00Z";
const failure = "서버가 제때 답하지 않았습니다. 잠시 뒤 다시 시도하세요";
const slowly = "오래 걸리고 있습니다. 다른 화면으로 가도 계속됩니다";
const vm = {
  id: "p-web", projectId: "p", name: "web", status: "Running", imageId: "i", machineTypeId: "small", cpu: 1, memoryBytes: 2 ** 30,
  rootDiskBytes: 2 ** 31, volumes: [], createdAt,
};

// serve answers everything but what silent takes, which gets no answer at all.
async function serve(page: Page, silent: (path: string, route: Route) => boolean, answers: Record<string, unknown> = {}) {
  await page.clock.install();
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (silent(path, route)) {
      return;
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: "jun", displayName: "Jun", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "P", description: "", createdAt }],
      "/projects/p/vms": [vm],
      ...answers,
    };
    return path === "/health"
      ? route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, containers: true, kubernetes: true, publicSubnets: true } })
      : route.fulfill({ json: { data: all[path] ?? [] } });
  });
}

test("a list without an answer says so after 30 seconds, once, and can be tried again", async ({ page }) => {
  let [asked, answering] = [0, false];
  await serve(page, (path) => path === "/projects/p/networks" && (asked++, !answering));
  await page.goto("/projects/p/vpcs");
  await expect.poll(() => asked).toBe(1);
  await page.clock.runFor(25_000);
  await expect(page.getByText(failure)).toHaveCount(0);
  await page.clock.runFor(6_000);
  await expect(page.getByRole("alert").filter({ hasText: failure }).first()).toBeVisible();
  await expect(page.getByText("VPC가 없습니다")).toHaveCount(0);

  // The list's own timer asks again.
  answering = true;
  await page.clock.runFor(16_000);
  await expect(page.getByText(failure)).toHaveCount(0);
  expect(asked).toBe(2);
});

test("a page that cannot tell who is logged in says so", async ({ page }) => {
  let answering = false;
  await serve(page, (path) => path === "/auth/me" && !answering);
  const asked = page.waitForRequest("**/auth/me");
  await page.goto("/projects/p/vpcs");
  await asked;
  await page.clock.runFor(31_000);
  await expect(page.getByRole("alert").filter({ hasText: failure })).toBeVisible();
  answering = true;
  await page.getByRole("button", { name: "새로 고침" }).click();
  await expect(page.getByRole("heading", { name: "VPC", exact: true })).toBeVisible();
});

test("what was read stays when only the next read has no answer", async ({ page }) => {
  let silent = false;
  await serve(page, (path) => path === "/projects/p/vms" && silent);
  await page.goto("/projects/p/vms");
  await expect(page.getByRole("link", { name: "web" })).toBeVisible();
  silent = true;
  await page.clock.runFor(16_000);
  await page.clock.runFor(31_000);
  await expect(page.getByRole("link", { name: "web" })).toBeVisible();
});

test("a new read takes the place of the one before, and leaving the page ends it", async ({ page }) => {
  let silent = false;
  const open = new Set<unknown>();
  const vms = (url: string) => url.endsWith("/projects/p/vms");
  page.on("request", (request) => vms(request.url()) && open.add(request));
  page.on("requestfailed", (request) => open.delete(request));
  page.on("requestfinished", (request) => open.delete(request));
  await serve(page, (path) => path === "/projects/p/vms" && silent);
  await page.goto("/projects/p/vms");
  await expect(page.getByRole("link", { name: "web" })).toBeVisible();
  await expect.poll(() => open.size).toBe(0);
  silent = true;
  for (let i = 0; i < 3; i++) {
    const asked = page.waitForRequest((request) => vms(request.url()));
    await page.getByRole("button", { name: "새로 고침" }).click();
    await asked;
  }
  await expect.poll(() => open.size).toBe(1);
  await page.getByRole("link", { name: "보안 그룹", exact: true }).click();
  await expect.poll(() => open.size).toBe(0);
});

test("a change is not cut off, however long it takes", async ({ page }) => {
  let held: Route | undefined;
  await serve(page, (path, route) => path === "/projects/p/networks" && route.request().method() === "POST" && ((held = route), true));
  let cut = false;
  page.on("requestfailed", (request) => (cut ||= request.method() === "POST"));
  await page.goto("/projects/p/vpcs/new");
  await page.getByLabel("이름", { exact: true }).fill("net");
  const submit = page.locator('button[type="submit"]');
  await submit.click();
  await expect.poll(() => held !== undefined).toBe(true);
  await page.clock.runFor(14_000);
  await expect(page.getByText(slowly)).toHaveCount(0);
  await page.clock.runFor(2_000);
  await expect(page.getByText(slowly)).toBeVisible();
  for (let i = 0; i < 9; i++) {
    await page.clock.runFor(30_000);
  }
  await expect(submit).toBeDisabled();
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "취소" })).toBeDisabled(); // it would not stop the change
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/slow-change.png` });
  }
  expect(cut).toBe(false);
  await held!.fulfill({ status: 201, json: { data: { id: "p-net", projectId: "p", name: "net", cidr: "10.0.0.0/16", status: "Ready", createdAt, subnets: [] } } });
  await expect(page).not.toHaveURL(/new$/);
});

test("a change goes on without its page, and does not call the user back", async ({ page }) => {
  let held: Route | undefined;
  let lists = 0;
  await serve(page, (path, route) => {
    if (path === "/projects/p/networks" && route.request().method() === "POST") {
      held = route;
      return true;
    }
    lists += path === "/projects/p/networks" ? 1 : 0;
    return false;
  });
  let cut = false;
  page.on("requestfailed", (request) => (cut ||= request.method() === "POST"));
  await page.goto("/projects/p/vpcs/new");
  await page.getByLabel("이름", { exact: true }).fill("net");
  await page.locator('button[type="submit"]').click();
  await expect.poll(() => held !== undefined).toBe(true);
  await page.getByRole("link", { name: "VPC", exact: true }).first().click();
  await expect(page).toHaveURL(/\/vpcs$/);
  expect(cut).toBe(false);
  const before = lists;
  await held!.fulfill({ status: 201, json: { data: { id: "p-net", projectId: "p", name: "net", cidr: "10.0.0.0/16", status: "Ready", createdAt, subnets: [] } } });
  await expect.poll(() => lists).toBeGreaterThan(before); // the list has it now
  await page.clock.runFor(1_000);
  await expect(page).toHaveURL(/\/vpcs$/);
});

for (const [what, path, url] of [
  ["users", "/admin/users", "/admin/users"],
  ["machine types", "/admin/machine-types", "/admin/machine-types"],
  ["audit log", "/admin/audit-logs", "/admin/audit"],
]) {
  test(`the ${what} that did not load are asked for until they have, and then no more`, async ({ page }) => {
    let [asked, answering] = [0, false];
    await serve(page, (at) => at === path && (asked++, !answering), {
      "/auth/me": { id: "root", displayName: "Root", role: "admin", mustChangePassword: false },
      "/admin/audit-logs": { entries: [], more: false },
      "/machine-types/custom": { enabled: false, maxCpu: 1, maxMemoryBytes: 2 ** 30, maxDiskBytes: 2 ** 30 },
    });
    await page.goto(url);
    await expect.poll(() => asked).toBe(1);
    await page.clock.runFor(31_000);
    await expect(page.getByRole("alert").filter({ hasText: failure }).first()).toBeVisible();
    answering = true;
    await page.clock.runFor(16_000);
    await expect(page.getByText(failure)).toHaveCount(0);
    const loaded = asked;
    await page.clock.runFor(60_000);
    expect(asked).toBe(loaded);
  });
}

// An answer that begins and does not end: what a route of Playwright cannot give.
async function halfAnswer(page: Page, end: string, text: string) {
  await page.addInitScript(([end, text]) => {
    const real = window.fetch;
    window.fetch = (input, init) => {
      if (!String(input).split("?")[0].endsWith(end)) {
        return real(input, init);
      }
      const body = new ReadableStream({
        start(to) {
          to.enqueue(new TextEncoder().encode(text));
          init?.signal?.addEventListener("abort", () => {
            (window as unknown as { cut: boolean }).cut = true;
            to.error(new DOMException("aborted", "AbortError"));
          });
        },
      });
      return Promise.resolve(new Response(body));
    };
  }, [end, text]);
}

test("an answer that stops halfway is given up too", async ({ page }) => {
  await serve(page, () => false);
  await halfAnswer(page, "/projects/p/networks", '{"data":[');
  await page.goto("/projects/p/vpcs");
  await expect(page.getByRole("heading", { name: "VPC", exact: true })).toBeVisible();
  await page.clock.runFor(31_000);
  await expect(page.getByRole("alert").filter({ hasText: failure }).first()).toBeVisible();
});

test("a container's logs are followed for as long as they go on", async ({ page }) => {
  await serve(page, () => false, {
    "/projects/p/containers/c": {
      id: "c", projectId: "p", name: "c", image: "nginx", status: "Running", reason: "", message: "", exitCode: null, restartCount: 0, ports: [], env: [], command: [], args: [], volumes: [],
      securityGroups: [], subnetId: "s", networkId: "n", privateIp: "10.0.0.2", cpuMillis: 100, memoryBytes: 2 ** 28, startedAt: createdAt, finishedAt: null, createdAt,
    },
  });
  await halfAnswer(page, "/logs", "hello from the container\n");
  await page.goto("/projects/p/containers/c");
  await page.getByRole("tab", { name: "로그" }).click();
  await page.clock.runFor(1_000);
  await expect(page.getByText("hello from the container")).toBeVisible();
  for (let i = 0; i < 4; i++) {
    await page.clock.runFor(30_000);
  }
  await expect(page.getByText("hello from the container")).toBeVisible();
  expect(await page.evaluate(() => (window as unknown as { cut?: boolean }).cut)).toBeUndefined();
});
