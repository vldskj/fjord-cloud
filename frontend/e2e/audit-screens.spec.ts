import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The audit log with the API answered here: what it asks for, and how it says what happened.
const entry = (id: number, fields: object) => ({
  id, at: "2026-12-26T08:42:10Z", userId: "minji", projectId: "platform", projectName: "Platform", action: "", targetId: "", status: 200,
  errorCode: "", count: 1, detail: "", result: "ok", ...fields,
});
const P = "/api/v1/projects/{projectID}";
const none = { projectId: "", projectName: "" };
const entries = [
  entry(90, { action: `DELETE ${P}/vms/{vmID}`, targetId: "platform-web-1", targetName: "Shop front", status: 204 }),
  entry(89, { ...none, userId: "jun", action: "GET /api/v1/admin/users", status: 403, errorCode: "ADMIN_REQUIRED", result: "refused", count: 3 }),
  entry(88, { action: `DELETE ${P}/vms/{vmID}/cdroms/{index}`, targetId: "platform-web-1/0", status: 409, errorCode: "NOT_IN_THE_TEXTS", result: "failed" }),
  entry(87, { ...none, userId: "admin", action: "PATCH /api/v1/admin/users/{userID}", targetId: "minji", detail: "name role:admin" }),
  entry(86, { ...none, userId: "", action: "POST /api/v1/auth/login", status: 401, errorCode: "LOGIN_FAILED", result: "refused", count: 27 }),
  entry(85, { projectId: "gone", projectName: "Old name", action: "POST /api/v1/something/new", targetId: "x", status: 0, result: "unknown" }),
  entry(83, { projectId: "platform", action: "PATCH /api/v1/admin/projects/{projectID}", targetId: "platform", detail: "cpuMillis:1500 diskBytes:10737418240" }),
  entry(84, { action: `GET ${P}/vms/{vmID}/console/stream`, targetId: "platform-web-1", status: 499, errorCode: "VM_NOT_FOUND", result: "cancelled" }),
];

async function serve(page: Page) {
  const asked: URLSearchParams[] = [];
  const state = { asked, fail: false, entries: entries as object[] };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const url = new URL(route.request().url());
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    switch (url.pathname.replace("/api/v1", "")) {
      case "/health":
        return route.fulfill({ json: { status: "ok" } });
      case "/auth/me":
        return reply({ id: "admin", displayName: "관리자", role: "admin", mustChangePassword: false });
      case "/projects":
      case "/admin/projects":
        return reply([{ id: "platform", name: "Platform" }]);
      case "/admin/audit-logs": {
        asked.push(url.searchParams);
        if (state.fail) {
          return route.fulfill({ status: 503, json: { error: { code: "API_STOPPING", message: "the api is restarting; try again" } } });
        }
        if (url.searchParams.get("q") === "nothing") {
          return reply({ entries: [], more: false });
        }
        return url.searchParams.has("before") ? reply({ entries: [entry(12, { action: `POST ${P}/vms`, targetId: "platform-old" })], more: false }) : reply({ entries: state.entries, more: true });
      }
    }
    return reply([]);
  });
  return state;
}

const row = (page: Page, text: string) => page.getByRole("row").filter({ hasText: text });

test("the audit log says who did what, and how it went", async ({ page }) => {
  await serve(page);
  await page.goto("/admin/users");
  await page.getByRole("navigation", { name: "주 메뉴" }).getByRole("link", { name: "작업 기록" }).click();
  await expect(page.getByRole("heading", { name: "작업 기록" })).toBeVisible();

  await expect(row(page, "가상 머신 삭제")).toContainText(/:10.*minji.*Shop frontplatform-web-1.*Platform.*성공/);
  await expect(row(page, "조회")).toContainText(/jun.*거절.*관리자만 할 수 있습니다 · 3번/);
  await expect(row(page, "설치 CD 빼기")).toContainText(/platform-web-1\/0.*실패NOT_IN_THE_TEXTS/);
  await expect(row(page, "사용자 수정")).toContainText("이름 · 역할: 관리자");
  await expect(page.locator("tr", { hasText: "vCPU 한도 1.5 · 디스크 한도 10 GiB" })).toHaveCount(1);
  await expect(row(page, "로그인")).toContainText(/없는 아이디.*거절.*27번/);
  await expect(row(page, "POST /api/v1/something/new")).toContainText(/Old name.*알 수 없음/);
  await expect(row(page, "가상 머신 콘솔 연결")).toContainText(/취소끝나기 전에 연결이 끊겼습니다$/);
  // It cannot be deleted.
  await expect(page.getByRole("main").getByRole("checkbox")).toHaveCount(0);
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/audit.png` });
  }

  await page.getByRole("button", { name: "조회" }).click();
  const dialog = page.getByRole("dialog", { name: "조회" });
  await expect(dialog).toContainText("GET /api/v1/admin/users");
  await expect(dialog).toContainText("거절 (403)");
  await expect(dialog).toContainText("ADMIN_REQUIRED");
  await expect(dialog).toContainText("1분 동안 3번");
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/audit-detail.png` });
  }
  await dialog.getByRole("button", { name: "닫기" }).click();
  await expect(dialog).toBeHidden();
  await page.getByRole("button", { name: "가상 머신 삭제" }).click();
  await expect(page.getByRole("dialog", { name: "가상 머신 삭제" })).toContainText("Shop frontplatform-web-1");
});

test("the audit log says what a change was to", async ({ page }) => {
  const state = await serve(page);
  state.entries = [
    ["volumes/{volumeID}/attach", "vm:web\u00a01", "가상 머신: web 1"],
    ["volumes/{volumeID}/grow", "sizeGiB:40", "크기: 40 GiB"],
    ["volumes/{volumeID}/revert", "snapshot:before", "스냅샷: before"],
    ["volumes", "vm:web snapshot:before", "가상 머신: web · 스냅샷: before"],
    ["load-balancers", "ports:80>8080,443>8443 targets:web,api", "포트: 80 → 8080, 443 → 8443 · 대상: web, api"],
    ["vms/{vmID}/moves", "from:kvm1 to:any how:running", "앞 호스트: kvm1 · 받을 호스트: 자동 · 켜 둔 채"],
    ["something/new", "constructor:x plain", "constructor:x · plain"],
  ].map(([path, detail, shown], i) => ({ ...entry(50 - i, { action: `POST ${P}/${path}`, targetId: `thing-${i}`, detail }), shown }));
  state.entries.push({ ...entry(40, { action: `PUT ${P}/vms/{vmID}/cdrom`, targetId: "thing-7", detail: "iso:Ubuntu\u00a026.04" }), shown: "ISO: Ubuntu 26.04" });
  state.entries.push({ ...entry(39, { action: `DELETE ${P}/vms/{vmID}`, targetId: "thing-8", detail: "volumes:data,logs" }), shown: "볼륨: data, logs" });
  await page.goto("/admin/audit");
  for (const { targetId, shown } of state.entries as Array<{ targetId: string; shown: string }>) {
    await expect(row(page, targetId)).toContainText(shown);
  }
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/audit-changes.png` });
  }
});

test("the audit log asks for what is picked, and for older entries", async ({ page }) => {
  const state = await serve(page);
  await page.goto("/admin/audit");
  await expect(row(page, "가상 머신 삭제")).toBeVisible();
  const week = Date.now() - Date.parse(state.asked[0].get("since") ?? "");
  expect(Math.round(week / 86_400_000)).toBe(7);
  expect([...state.asked[0].keys()]).toEqual(["since"]);

  await page.getByRole("button", { name: "이전 기록 더 보기" }).click();
  await expect(row(page, "platform-old")).toBeVisible();
  await expect(row(page, "가상 머신 삭제")).toBeVisible();
  expect(state.asked.at(-1)?.get("before")).toBe("84");
  await expect(page.getByRole("button", { name: "이전 기록 더 보기" })).toBeHidden();

  await page.getByLabel("프로젝트", { exact: true }).selectOption("platform");
  await page.getByLabel("결과").selectOption("refused");
  await page.getByLabel("기간").selectOption("0");
  await expect.poll(() => state.asked.at(-1)?.toString()).toBe("projectId=platform&result=refused");
  await page.getByLabel("사용자 또는 대상으로 찾기").fill(" nothing ");
  await expect(page.getByText("조건에 맞는 기록이 없습니다.")).toBeVisible();
  expect(state.asked.at(-1)?.get("q")).toBe("nothing");

  state.fail = true;
  await page.getByLabel("결과").selectOption("ok");
  await expect(page.getByRole("alert")).toHaveText("서버를 다시 시작하는 중입니다. 잠시 후 다시 시도하세요");
});
