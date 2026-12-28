import { expect, test } from "@playwright/test";
import type { Page, Route } from "@playwright/test";

// Changes that end after the user went to another page.
const createdAt = "2026-12-28T00:00:00Z";
const vm = {
  id: "p-web", projectId: "p", name: "web", status: "Stopped", imageId: "i", machineTypeId: "small", cpu: 1, memoryBytes: 2 ** 30,
  rootDiskBytes: 2 ** 31, volumes: [], securityGroups: [], createdAt,
};
const network = { id: "p-net", projectId: "p", name: "net", cidr: "10.0.0.0/16", status: "Ready", createdAt };
const subnet = { id: "p-front", networkId: "p-net", name: "front", cidr: "10.0.1.0/24", gateway: "10.0.1.1", type: "private", status: "Ready", createdAt };
const image = { id: "i", name: "cirros", osType: "linux", scope: "public", status: "Ready", format: "qcow2", virtualSizeBytes: 2 ** 30, createdAt };
const size = { id: "small", name: "small", cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 31, enabled: true };

const rule = (n: number) => ({ id: `r${n}`, direction: "inbound", protocol: "tcp", portMin: 8000 + n, portMax: 8000 + n, remoteCidr: "10.0.0.0/16", description: "", createdAt });
const group = { id: "g", projectId: "p", networkId: "p-net", networkName: "net", name: "web-in", description: "", isDefault: false, createdAt, rules: [rule(1), rule(2), rule(3)], vms: [], containers: [] };

// open serves the console and holds the change that method and path name.
async function open(page: Page, path: string, method: string, held: string, user = () => "jun") {
  const waiting: Route[] = [];
  let loggedOut = false;
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const at = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (route.request().method() === method && at === held) {
      waiting.push(route);
      return;
    }
    const all: Record<string, unknown> = {
      "/auth/me": { id: user(), displayName: user(), role: "user", mustChangePassword: false },
      "/auth/login": { id: user(), displayName: user(), role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "P", description: "", createdAt }],
      "/projects/p/vms": [vm, { ...vm, id: "p-db", name: "db" }],
      "/projects/p/vms/p-web": { virtualMachine: vm, runtimeStatus: "Stopped", failureReason: "", failureMessage: "", conditions: [], events: [] },
      "/projects/p/networks": [network],
      "/projects/p/networks/p-net/subnets": [subnet],
      "/projects/p/images": [image],
      "/projects/p/security-groups/g": group,
      "/machine-types": [size],
      "/machine-types/custom": { enabled: false, maxCpu: 1, maxMemoryBytes: 2 ** 30, maxRootDiskBytes: 2 ** 31 },
    };
    if (at === "/auth/logout") {
      loggedOut = true;
      return route.fulfill({ status: 204 });
    }
    if (at === "/auth/login") {
      loggedOut = false;
    } else if (loggedOut) {
      return route.fulfill({ status: 401, json: { error: { code: "LOGIN_REQUIRED", message: "log in" } } });
    }
    return at === "/health"
      ? route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, containers: true, kubernetes: true, publicSubnets: true, keyPairs: true } })
      : route.fulfill({ json: { data: all[at] ?? [] } });
  });
  await page.goto(path);
  return waiting;
}

const notices = (page: Page) => page.locator(".notices .alert");
const elsewhere = async (page: Page) => {
  await page.getByRole("link", { name: "볼륨", exact: true }).click();
  await expect(page).toHaveURL(/\/volumes$/);
  // The address changes first. Until the page that was left has gone it shows a failure itself.
  await expect(page.getByRole("heading", { name: "볼륨", exact: true, level: 1 })).toBeVisible();
};
const refuse = (route: Route, code: string, message = "no") => route.fulfill({ status: 409, json: { error: { code, message } } });

async function makeVPC(page: Page) {
  await page.getByLabel("이름", { exact: true }).fill("net-2");
  await page.locator('button[type="submit"]').click();
}

async function makeVM(page: Page) {
  await page.getByLabel("가상 머신 이름").fill("web-2");
  await page.getByLabel("비밀번호", { exact: true }).fill("hunter2-secret");
  await page.locator('button[type="submit"]').click();
}

async function deleteVM(page: Page) {
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: "삭제", exact: true }).click();
}

const changes = [
  { what: "VPC 만들기", name: "net-2", path: "/projects/p/vpcs/new", method: "POST", at: "/projects/p/networks", run: makeVPC, to: /\/vpcs$/, made: { ...network, id: "p-net-2", subnets: [] } },
  { what: "가상 머신 만들기", name: "web-2", path: "/projects/p/vms/new", method: "POST", at: "/projects/p/vms", run: makeVM, to: /\/vms$/, made: { ...vm, id: "p-web-2" } },
  { what: "가상 머신 삭제", name: "web", path: "/projects/p/vms/p-web", method: "DELETE", at: "/projects/p/vms/p-web", run: deleteVM, to: /\/vms$/, made: {} },
];

for (const { what, name, path, method, at, run, to, made } of changes) {
  test(`${what}: ends without a word or a move when the user is elsewhere`, async ({ page }) => {
    const waiting = await open(page, path, method, at);
    await run(page);
    await expect.poll(() => waiting.length).toBe(1);
    await elsewhere(page);
    const answered = page.waitForResponse((response) => response.request().method() === method);
    await waiting[0].fulfill({ json: { data: made } });
    await answered;
    await page.waitForTimeout(300);
    await expect(page).toHaveURL(/\/volumes$/);
    await expect(notices(page)).toHaveCount(0);
  });

  test(`${what}: a failure is told where the user is, until it is closed`, async ({ page }) => {
    const waiting = await open(page, path, method, at);
    await run(page);
    await expect.poll(() => waiting.length).toBe(1);
    await elsewhere(page);
    await refuse(waiting[0], "SOMETHING_NEW", "bad value hunter2-secret");
    await expect(notices(page)).toHaveCount(1);
    await expect(notices(page)).toContainText(`${what} 실패: ${name}`);
    await expect(notices(page)).not.toContainText("hunter2");
    if (process.env.SHOTS) {
      await page.screenshot({ path: `${process.env.SHOTS}/notice-${name}.png` });
    }
    await notices(page).getByRole("link", { name: "목록 보기" }).click();
    await expect(page).toHaveURL(to);
    await expect(notices(page)).toHaveCount(1);
    await notices(page).getByRole("button", { name: "닫기" }).click();
    await expect(notices(page)).toHaveCount(0);
  });

  test(`${what}: a failure in sight is told once, in its place`, async ({ page }) => {
    const waiting = await open(page, path, method, at);
    await run(page);
    await expect.poll(() => waiting.length).toBe(1);
    await refuse(waiting[0], "VM_DELETING");
    await expect(page.getByRole("alert")).toHaveCount(1);
    await expect(notices(page)).toHaveCount(0);
  });
}

test("several that fail together are told together", async ({ page }) => {
  const waiting = await open(page, "/projects/p/vms", "POST", "/projects/p/vms/p-web/start");
  await page.getByRole("checkbox", { name: "web 선택" }).check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /시작/ }).first().click();
  await expect.poll(() => waiting.length).toBe(1);
  await elsewhere(page);
  await refuse(waiting[0], "VM_DELETING");
  await expect(notices(page)).toContainText("가상 머신 시작 실패: web");
});

test("a delete from a list that was left with Back is told too", async ({ page }) => {
  const waiting = await open(page, "/projects/p/volumes", "DELETE", "/projects/p/vms/p-web");
  await page.getByRole("link", { name: "가상 머신", exact: true }).click();
  await page.getByRole("checkbox", { name: "web 선택" }).check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /삭제/ }).click();
  await page.getByRole("dialog").getByRole("button", { name: /삭제/ }).click();
  await expect.poll(() => waiting.length).toBe(1);
  await page.goBack();
  // Until the list has gone it shows the failure itself.
  await expect(page.getByRole("checkbox", { name: "web 선택" })).toHaveCount(0);
  await refuse(waiting[0], "VM_DELETING");
  await expect(notices(page)).toHaveCount(1);
  await expect(notices(page)).toContainText("가상 머신 삭제 실패: web");
});

test("a rule that could not be added is told of elsewhere", async ({ page }) => {
  const waiting = await open(page, "/projects/p/security-groups/g/rules/new?direction=inbound", "POST", "/projects/p/security-groups/g/rules");
  await page.getByLabel("1번째 규칙 출발지").fill("10.0.0.0/16");
  await page.locator('button[type="submit"]').click();
  await expect.poll(() => waiting.length).toBe(1);
  await elsewhere(page);
  await refuse(waiting[0], "SOMETHING_NEW");
  await expect(notices(page)).toContainText("규칙 추가 실패: web-in");
});

for (const [what, refused] of [["failed", true], ["is still being applied", false]] as const) {
  test(`rules deleted on a page that was left are told of only when that failed: it ${what}`, async ({ page }) => {
    const waiting = await open(page, "/projects/p/volumes", "POST", "/projects/p/security-groups/g/rules/delete");
    await page.evaluate(() => {
      window.history.pushState(null, "", "/projects/p/security-groups/g");
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
    await page.getByRole("checkbox", { name: "모두 선택" }).check();
    await page.getByRole("button", { name: "삭제", exact: true }).click();
    await page.getByRole("dialog").getByRole("button", { name: /3개/ }).click();
    await expect.poll(() => waiting.length).toBe(1);
    expect(waiting[0].request().postDataJSON()).toEqual({ ruleIds: ["r1", "r2", "r3"] });
    await page.goBack();
    await expect(page.getByRole("checkbox", { name: "모두 선택" })).toHaveCount(0);
    if (refused) {
      await refuse(waiting[0], "SOMETHING_NEW");
      await expect(notices(page)).toHaveCount(1);
      await expect(notices(page)).toContainText("규칙 삭제 실패: 3개");
      await expect(notices(page)).not.toContainText("800");
      expect(waiting).toHaveLength(1); // nothing went that it could have waited for
    } else {
      const answered = page.waitForResponse((response) => response.url().endsWith("/rules/delete"));
      await waiting[0].fulfill({ status: 202, json: { applying: true } });
      await answered;
      await page.waitForTimeout(300);
      await expect(notices(page)).toHaveCount(0);
    }
  });
}

test("a delete of rules that takes long says that it goes on", async ({ page }) => {
  await page.clock.install();
  const waiting = await open(page, "/projects/p/security-groups/g", "POST", "/projects/p/security-groups/g/rules/delete");
  await page.getByRole("checkbox", { name: "모두 선택" }).check();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: /3개/ }).click();
  await expect.poll(() => waiting.length).toBe(1);
  await expect(dialog.getByText("오래 걸리고 있습니다")).toHaveCount(0);
  await page.clock.runFor(16_000);
  await expect(dialog.getByText("오래 걸리고 있습니다")).toBeVisible();
  await waiting[0].fulfill({ status: 204 });
  await expect(dialog).toBeHidden();
});

test("a failure is for the one who was logged in", async ({ page }) => {
  let user = "jun";
  const waiting = await open(page, "/projects/p/vpcs/new", "POST", "/projects/p/networks", () => user);
  await makeVPC(page);
  await expect.poll(() => waiting.length).toBe(1);
  await elsewhere(page);
  await refuse(waiting[0], "VM_DELETING");
  await expect(notices(page)).toHaveCount(1);
  await page.getByRole("link", { name: "VPC", exact: true }).first().click();
  await page.getByRole("button", { name: "VPC 만들기" }).click();
  await makeVPC(page);
  await expect.poll(() => waiting.length).toBe(2);

  await page.getByRole("button", { name: "jun" }).click();
  user = "minji";
  await page.getByText("로그아웃").click();
  await page.getByLabel("아이디").fill("minji");
  await page.getByLabel("비밀번호").fill("pw");
  await page.locator('button[type="submit"]').click();
  await expect(page.getByRole("button", { name: "minji" })).toBeVisible();
  await refuse(waiting[1], "VM_DELETING"); // it was made by the other one
  await page.waitForTimeout(300);
  await expect(notices(page)).toHaveCount(0);
});

// The page can have gone from sight before React has run its effects' cleanup. A failure right then is not lost.
test("a failure in the very moment that the page goes is told of", async ({ page }) => {
  await page.addInitScript(() => {
    const send = window.fetch.bind(window);
    window.fetch = (input, init) =>
      String(input).endsWith("/rules/delete")
        ? new Promise((_, reject) => {
            new MutationObserver((_, observer) => {
              if (!document.querySelector("[role=dialog]")) {
                observer.disconnect();
                reject(new TypeError("cut off"));
              }
            }).observe(document.body, { childList: true, subtree: true });
          })
        : send(input, init);
  });
  await open(page, "/projects/p/volumes", "POST", "/never");
  await page.evaluate(() => {
    window.history.pushState(null, "", "/projects/p/security-groups/g");
    window.dispatchEvent(new PopStateEvent("popstate"));
  });
  await page.getByRole("checkbox", { name: "모두 선택" }).check();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await page.getByRole("dialog").getByRole("button", { name: /3개/ }).click();
  await page.goBack();
  await expect(notices(page)).toContainText("규칙 삭제 실패: 3개", { timeout: 5000 });
});
