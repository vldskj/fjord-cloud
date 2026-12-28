import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// Login, admin mode and the account screens with the API answered here: what they send and where they lead. What the
// API lets through is tested in the backend.
type Me = { id: string; displayName: string; role: string; mustChangePassword: boolean };
type Reply = { status: number; code?: string; leftovers?: string[]; retryAfter?: number; data?: unknown };

const admin: Me = { id: "admin", displayName: "관리자", role: "admin", mustChangePassword: false };
const minji: Me = { id: "minji", displayName: "김민지", role: "user", mustChangePassword: false };
const createdAt = "2026-12-24T05:20:00Z";
const empty = { vms: 0, containers: 0, kubernetesClusters: 0, volumes: 0, snapshots: 0, images: 0, networks: 0, loadBalancers: 0, floatingIps: 0 };
const GiB = 1024 ** 3;
const platform = {
  id: "platform", name: "Platform", description: "Shared platform", createdAt, memberCount: 1,
  cpuMillis: 10250, memoryBytes: 21 * GiB, diskBytes: 340 * GiB,
  contents: { ...empty, vms: 4, containers: 2, snapshots: 3, networks: 1, floatingIps: 1 },
};
const data = { id: "data", name: "Data", description: "", createdAt, memberCount: 0, cpuMillis: 0, memoryBytes: 0, diskBytes: 0, contents: empty };
const user = (id: string, displayName: string, fields: object = {}) => ({
  id, displayName, role: "user", disabled: false, mustChangePassword: false, createdAt, lastLoginAt: createdAt, projects: [], ...fields,
});

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png` });
  }
};

async function serve(page: Page, me: Me | null, overrides: Record<string, (body: Record<string, unknown>) => Reply> = {}) {
  const state = {
    me,
    projects: [data, platform] as (typeof platform)[],
    users: [
      user("admin", "관리자", { role: "admin" }),
      user("minji", "김민지", { projects: [{ id: "platform", name: "Platform" }] }),
      user("dohyun", "최도현", { lastLoginAt: null }),
      user("seoyeon", "이서연", { disabled: true }),
    ],
    calls: [] as { call: string; body?: Record<string, unknown> }[],
    overrides,
  };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const call = `${request.method()} ${new URL(request.url()).pathname.replace("/api/v1", "")}`;
    const body = (request.postDataJSON() ?? {}) as Record<string, unknown>;
    if (request.method() !== "GET") {
      state.calls.push({ call, body });
    }
    const reply = ({ status, code, leftovers, retryAfter, data }: Reply) =>
      status === 204 ? route.fulfill({ status }) : route.fulfill({ status, headers: retryAfter ? { "Retry-After": String(retryAfter) } : {}, json: code ? { error: { code, message: code, leftovers } } : { data } });
    const ok = (data: unknown) => reply({ status: 200, data });
    if (state.overrides[call]) {
      return reply(state.overrides[call](body));
    }
    if (call === "GET /health") {
      return route.fulfill({ json: { status: "ok", containers: true, snapshots: true } });
    }
    if (call === "POST /auth/login") {
      state.me = body.id === "admin" ? admin : minji;
      return ok(state.me);
    }
    if (!state.me) {
      return reply({ status: 401, code: "LOGIN_REQUIRED" });
    }
    switch (call) {
      case "GET /auth/me":
        return ok(state.me);
      case "POST /auth/logout":
        state.me = null;
        return reply({ status: 204 });
      case "PUT /auth/password":
        state.me = { ...state.me, mustChangePassword: false };
        return reply({ status: 204 });
      case "GET /projects":
      case "GET /admin/projects":
        return ok(state.projects);
      case "GET /admin/projects/platform":
        return ok(platform);
      case "GET /admin/projects/platform/members":
        return ok([{ id: "minji", displayName: "김민지", disabled: false, addedAt: createdAt }]);
      case "GET /admin/users":
        return ok(state.users);
      case "PATCH /admin/users/minji":
        return ok(state.users[1]);
      case "GET /preflight":
        return ok({ status: "ready", checks: [] });
    }
    return request.method() === "GET" ? ok([]) : reply({ status: 204 });
  });
  return state;
}

const menu = (page: Page) => page.getByRole("navigation", { name: "주 메뉴" });

async function login(page: Page, id: string) {
  await page.getByLabel("아이디").fill(id);
  await page.getByLabel("비밀번호").fill("correct horse");
  await page.getByRole("button", { name: "로그인" }).click();
}

test("login comes first and leads back to the page asked for", async ({ page }) => {
  const state = await serve(page, null, { "POST /auth/login": () => ({ status: 401, code: "LOGIN_FAILED" }) });
  await page.goto("/projects/platform/volumes");
  await expect(page).toHaveURL(/\/login\?next=%2Fprojects%2Fplatform%2Fvolumes$/);
  await login(page, "minji");
  await expect(page.getByRole("alert")).toHaveText("아이디 또는 비밀번호가 맞지 않습니다.");
  await expect(page.getByLabel("비밀번호")).toHaveValue("");
  await shot(page, "login-failed");
  state.overrides["POST /auth/login"] = () => ({ status: 429, code: "LOGIN_LOCKED" });
  await login(page, "minji");
  await expect(page.getByRole("alert")).toHaveText("로그인에 여러 번 실패했습니다. 5분 뒤에 다시 시도하세요.");
  delete state.overrides["POST /auth/login"];
  await page.getByLabel("로그인 상태 유지").check();
  await login(page, "minji");
  await expect(page).toHaveURL(/\/projects\/platform\/volumes$/);
  expect(state.calls.at(-1)?.body).toEqual({ id: "minji", password: "correct horse", remember: true });
});

for (const next of ["//evil.example/x", "/\\evil.example", "https://evil.example", "/.//evil.example", "/login?next=/login", "javascript:alert(1)"]) {
  test(`login does not lead to ${next}`, async ({ page }) => {
    await serve(page, null);
    await page.goto(`/login?next=${encodeURIComponent(next)}`);
    await login(page, "minji");
    await expect(page).toHaveURL(/^http:\/\/[^/]+\/projects\/data$/);
  });
}

test("a temporary password has to be changed before anything else", async ({ page }) => {
  const state = await serve(page, { ...minji, mustChangePassword: true });
  await page.goto("/projects/platform/volumes");
  await expect(page.getByText("임시 비밀번호를 바꿔야 계속할 수 있습니다.")).toBeVisible();
  await expect(page.getByRole("button", { name: "로그아웃" })).toBeVisible();
  const submit = page.getByRole("button", { name: "변경", exact: true });
  await page.getByLabel("현재 비밀번호").fill("kT7m-Rq2x-Vb9d");
  await page.getByLabel("새 비밀번호", { exact: true }).fill("a new password");
  await page.getByLabel("새 비밀번호 확인").fill("a new passwor");
  await expect(submit).toBeDisabled();
  await shot(page, "password");
  await page.getByLabel("새 비밀번호 확인").fill("a new password");
  await submit.click();
  await expect(page).toHaveURL(/\/projects\/platform\/volumes$/);
  expect(state.calls).toEqual([{ call: "PUT /auth/password", body: { current: "kT7m-Rq2x-Vb9d", new: "a new password" } }]);
});

// The switch follows the address, a moment after the click. uncheck() looks at it at once, and fails on a slow machine.
const adminSwitch = (page: Page) => page.getByRole("switch", { name: "관리자 모드" });

test("admin mode has a menu of its own", async ({ page }) => {
  await serve(page, admin);
  await page.goto("/projects/platform/volumes");
  await expect(menu(page).getByRole("link", { name: "볼륨" })).toBeVisible();
  await expect(menu(page).getByRole("link", { name: "클러스터" })).toHaveCount(0);
  await page.getByText("관리자 모드").click();
  await expect(page).toHaveURL(/\/admin\/cluster$/);
  await expect(menu(page).getByRole("link")).toHaveText(["클러스터", "머신 타입", "공용 이미지", "프로젝트", "사용자", "작업 기록"]);
  await expect(page.getByLabel("프로젝트 선택")).toHaveCount(0);
  await shot(page, "admin-cluster");
  await adminSwitch(page).click({ force: true });
  await expect(page).toHaveURL(/\/projects\/platform$/);
  await expect(page.getByLabel("프로젝트 선택")).toHaveValue("platform");
});

test("looking at a project in admin mode does not change the one to go back to", async ({ page }) => {
  await serve(page, admin);
  await page.goto("/projects/data/volumes");
  await page.getByText("관리자 모드").click();
  await menu(page).getByRole("link", { name: "프로젝트" }).click();
  await page.getByRole("link", { name: "Platform" }).click();
  await expect(page.getByRole("heading", { name: "Platform" })).toBeVisible();
  await adminSwitch(page).click({ force: true });
  await expect(page).toHaveURL(/\/projects\/data$/);
});

test("a user has no admin mode", async ({ page }) => {
  await serve(page, minji);
  await page.goto("/admin/users");
  await expect(page).toHaveURL(/\/projects\/data$/);
  await expect(page.getByRole("button", { name: "김민지" })).toBeVisible();
  await expect(page.getByRole("switch", { name: "관리자 모드" })).toHaveCount(0);
});

test("a user without a project is told so and can log out", async ({ page }) => {
  const state = await serve(page, minji);
  state.projects = [];
  await page.goto("/");
  await expect(page.getByText("속한 프로젝트가 없습니다. 관리자에게 요청하세요.")).toBeVisible();
  await shot(page, "no-project");
  await page.getByRole("button", { name: "김민지" }).click();
  await page.getByRole("menuitem", { name: "로그아웃" }).click();
  await expect(page).toHaveURL(/\/login/);
});

test("a project that is taken away stops being shown", async ({ page }) => {
  const state = await serve(page, minji);
  await page.goto("/projects/platform/volumes");
  await expect(page.getByRole("heading", { name: "볼륨" })).toBeVisible();
  state.projects = [data];
  state.overrides["GET /projects/platform/volumes"] = () => ({ status: 404, code: "PROJECT_NOT_FOUND" });
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange"))); // looks again when the tab is looked at
  await expect(page.getByText("프로젝트를 찾을 수 없습니다")).toBeVisible();
  await page.getByRole("link", { name: "대시보드로" }).click();
  await expect(page).toHaveURL(/\/projects\/data$/);
});

test("the next one to log in sees nothing of the last", async ({ page }) => {
  const state = await serve(page, admin);
  await page.goto("/admin/users");
  await expect(page.getByText("최도현")).toBeVisible();
  await page.getByRole("button", { name: "관리자", exact: true }).click();
  await page.getByRole("menuitem", { name: "로그아웃" }).click();
  await expect(page.getByRole("heading", { name: "로그인" })).toBeVisible();
  state.projects = [data];
  await login(page, "minji");
  await expect(page).toHaveURL(/\/projects\/data$/);
  await expect(page.getByLabel("프로젝트 선택").locator("option")).toHaveText(["Data"]);
});

test("a login in another tab after the session ended shows nothing of the last user", async ({ page }) => {
  const state = await serve(page, admin);
  await page.goto("/projects/platform/volumes");
  await expect(page.getByLabel("프로젝트 선택").locator("option")).toHaveText(["Data", "Platform"]);
  state.me = null;
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect(page).toHaveURL(/\/login/);
  state.me = minji;
  // Nothing new arrives, so what is shown could only come from before.
  state.overrides["GET /projects"] = () => ({ status: 500, code: "PROJECTS_UNAVAILABLE" });
  // A look while the one before is still being answered asks nothing anew, so look until the login is seen.
  await expect(async () => {
    await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
    await expect(page.getByRole("button", { name: "김민지" })).toBeVisible({ timeout: 1000 });
  }).toPass({ timeout: 30000 });
  await expect(page.getByLabel("프로젝트 선택").locator("option")).toHaveCount(0);
});

test("an ended session leads to the login", async ({ page }) => {
  const state = await serve(page, admin);
  await page.goto("/admin/users");
  await expect(page.getByText("최도현")).toBeVisible();
  // It ends with the request that the click makes: were it over before, a refresh could lead to the login before the click.
  state.overrides["GET /admin/projects"] = () => {
    state.me = null;
    return { status: 401, code: "LOGIN_REQUIRED" };
  };
  await menu(page).getByRole("link", { name: "프로젝트" }).click();
  await expect(page).toHaveURL(/\/login\?next=%2Fadmin%2Fprojects$/);
});

test("users: list, create, reset and disable", async ({ page }) => {
  const state = await serve(page, admin, {
    "POST /admin/users": (body) =>
      body.id === "minji"
        ? { status: 409, code: "USER_ID_TAKEN" }
        : { status: 201, data: { user: user(String(body.id), String(body.displayName)), temporaryPassword: "kT7m-Rq2x-Vb9d" } },
    "POST /admin/users/minji/reset-password": () => ({ status: 200, data: { temporaryPassword: "Aa2b-Cc3d-Ee4f" } }),
  });
  await page.goto("/admin/users");
  const row = (name: string) => page.getByRole("row", { name });
  await expect(row("최도현")).toContainText("첫 로그인 전");
  await expect(row("이서연")).toContainText("비활성화됨");
  await expect(row("김민지")).toContainText("Platform");
  await page.getByRole("button", { name: "관리자 작업" }).click();
  await expect(page.getByRole("menuitem", { name: /비활성화/ })).toBeDisabled();
  await expect(page.getByRole("menuitem", { name: /비밀번호 초기화/ })).toBeDisabled();
  await shot(page, "users-menu");
  await page.keyboard.press("Escape");

  await page.getByRole("button", { name: "사용자 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("아이디").fill("minji");
  await dialog.getByLabel("이름").fill("정하나");
  await dialog.getByLabel("Data").check();
  await shot(page, "users-create");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect(dialog.getByRole("alert")).toHaveText("같은 아이디의 사용자가 이미 있습니다");
  await dialog.getByLabel("아이디").fill("Hana");
  await expect(dialog.getByRole("button", { name: "만들기" })).toBeDisabled();
  await dialog.getByLabel("아이디").fill("hana");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect(page.getByTestId("temporary-password")).toHaveText("kT7m-Rq2x-Vb9d");
  expect(state.calls.at(-1)?.body).toEqual({ id: "hana", displayName: "정하나", role: "user", projectIds: ["data"] });
  await page.keyboard.press("Escape");
  await page.mouse.click(5, 500);
  await expect(page.getByTestId("temporary-password")).toBeVisible();
  await shot(page, "users-secret");
  await dialog.getByRole("button", { name: "닫기" }).click();
  await expect(dialog).toHaveCount(0);

  await page.getByRole("button", { name: "김민지 작업" }).click();
  await page.getByRole("menuitem", { name: "비밀번호 초기화" }).click();
  await dialog.getByRole("button", { name: "초기화" }).click();
  await expect(page.getByTestId("temporary-password")).toHaveText("Aa2b-Cc3d-Ee4f");
  await dialog.getByRole("button", { name: "닫기" }).click();

  await page.getByRole("button", { name: "김민지 작업" }).click();
  await page.getByRole("menuitem", { name: "비활성화" }).click();
  await dialog.getByRole("button", { name: "비활성화" }).click();
  await expect(dialog).toHaveCount(0);
  expect(state.calls.at(-1)).toEqual({ call: "PATCH /admin/users/minji", body: { disabled: true } });
});

test("projects: create, and members of one", async ({ page }) => {
  const state = await serve(page, admin, { "POST /admin/projects": () => ({ status: 201, data: platform }) });
  await page.goto("/admin/projects");
  await shot(page, "projects");
  await page.getByRole("button", { name: "프로젝트 만들기" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("이름").fill("Web");
  for (const bad of ["a-b", "2x", "public", "Web"]) {
    await dialog.getByLabel("프로젝트 ID").fill(bad);
    await expect(dialog.getByRole("button", { name: "만들기" })).toBeDisabled();
  }
  await dialog.getByLabel("프로젝트 ID").fill("web");
  await shot(page, "projects-create");
  await dialog.getByRole("button", { name: "만들기" }).click();
  await expect(dialog).toHaveCount(0);
  expect(state.calls.at(-1)?.body).toEqual({ id: "web", name: "Web", description: "" });

  await page.getByRole("link", { name: "Platform" }).click();
  await expect(page.getByRole("heading", { name: "Platform" })).toBeVisible();
  await page.getByRole("button", { name: "멤버 추가" }).click();
  // Not the admin, the member or the disabled one.
  await expect(dialog.getByRole("checkbox")).toHaveCount(1);
  await dialog.getByLabel("최도현").check();
  await shot(page, "members-add");
  await dialog.getByRole("button", { name: "추가" }).click();
  await expect(dialog).toHaveCount(0);
  expect(state.calls.at(-1)).toEqual({ call: "POST /admin/projects/platform/members", body: { userIds: ["dohyun"] } });
  await page.getByLabel("김민지 선택").check();
  await shot(page, "project-detail");
  await page.getByRole("button", { name: "제거" }).click();
  await dialog.getByRole("button", { name: "제거" }).click();
  await expect(dialog).toHaveCount(0);
  expect(state.calls.at(-1)?.call).toBe("DELETE /admin/projects/platform/members/minji");
});

test("removing a member tells what becomes of their kubeconfig, where there are clusters", async ({ page }) => {
  let clusters = 1;
  let refuse = false;
  const access = { mine: null, stuck: [] as object[], admins: [{ name: "ci-admin", subjects: ["default/ci"] }], adminsUnknown: false, unchecked: false, removed: [] };
  const state = await serve(page, admin, {
    "GET /admin/projects/platform": () => ({ status: 200, data: { ...platform, contents: { ...platform.contents, kubernetesClusters: clusters } } }),
    "GET /projects/platform/kubernetes-clusters": () => ({ status: 200, data: ["shop", "blog"].map((name) => ({ id: `k8s-${name}`, name, status: "Running", workers: [], access: name === "shop" ? access : { ...access, stuck: [], admins: [] } })) }),
    "DELETE /projects/platform/kubernetes-clusters/k8s-blog/kubeconfigs": () => ({ status: 202 }),
    "DELETE /projects/platform/kubernetes-clusters/k8s-shop/kubeconfigs": () => (refuse ? { status: 503, code: "DATABASE_UNAVAILABLE" } : { status: 202 }),
  });
  const dialog = page.getByRole("dialog");
  const open = async () => {
    await page.goto("/admin/projects/platform");
    await page.getByLabel("김민지 선택").check();
    await page.getByRole("button", { name: "제거" }).click();
    await expect(dialog.getByText("김민지")).toBeVisible();
  };
  const calls = () => state.calls.map((item) => item.call);
  const revoke = "DELETE /projects/platform/kubernetes-clusters/k8s-shop/kubeconfigs";
  const remove = "DELETE /admin/projects/platform/members/minji";
  const other = revoke.replace("shop", "blog");

  clusters = 0;
  await open();
  await expect(dialog.getByText("kubeconfig")).toHaveCount(0);

  clusters = 1;
  await open();
  await expect(dialog.getByText("받은 kubeconfig는 쓸 수 없게 됩니다")).toBeVisible();
  await expect(dialog.getByRole("row").filter({ hasText: "ci-admin" })).toContainText("default/ci");
  await expect(dialog.getByText("이 목록에 없다고 안전하다는 뜻은 아닙니다.")).toBeVisible();
  await shot(page, "members-remove");

  // They are removed first, whatever becomes of the others' kubeconfigs.
  refuse = true;
  await dialog.getByText("남은 멤버의 kubeconfig도 끊기").click();
  await dialog.getByRole("button", { name: "제거" }).click();
  await expect(dialog.getByText("제거했습니다. 남은 멤버의 kubeconfig는 끊지 못했습니다")).toBeVisible();
  await expect(dialog.getByText("shop: ")).toBeVisible();
  expect(calls()).toEqual([remove, revoke, other]);
  await shot(page, "members-not-revoked");
  refuse = false;
  await dialog.getByRole("button", { name: "다시 끊기" }).click();
  await expect(dialog).toHaveCount(0);
  expect(calls()).toEqual([remove, revoke, other, revoke]); // the one where it worked is left alone

  access.stuck = [{ userId: "minji", displayName: "김민지", reason: "UNREACHABLE", by: "" }];
  await open();
  await expect(page.getByText("shop: 김민지의 것입니다. 클러스터가 응답하지 않아")).toBeVisible();
  await dialog.getByText("남은 멤버의 kubeconfig도 끊기").click();
  await dialog.getByRole("button", { name: "제거" }).click();
  await expect(dialog).toHaveCount(0);
  expect(calls()).toEqual([remove, revoke, other, revoke, remove, revoke, other]);
  await shot(page, "members-stuck");
});

test("too many changes: the screen says when to try again", async ({ page }) => {
  await serve(page, admin, {
    "DELETE /admin/projects/platform/members/minji": () => ({ status: 429, code: "TOO_MANY_CHANGES", retryAfter: 37 }),
  });
  await page.goto("/admin/projects/platform");
  await page.getByLabel("김민지 선택").check();
  await page.getByRole("button", { name: "제거" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: "제거" }).click();
  await expect(dialog).toContainText("37초 뒤에 다시 시도하세요");
});

test("a file that comes when the user has too many uploads leaves no image behind", async ({ page }) => {
  const state = await serve(page, minji, {
    "POST /projects/platform/images": (body) => ({ status: 201, data: { id: "platform-disk", name: body.name, scope: "project", status: "Uploading" } }),
  });
  await page.route("**/images/platform-disk/upload", (route) =>
    route.fulfill({ status: 429, json: { error: { code: "TOO_MANY_UPLOADS", message: "too many" } } }),
  );
  await page.goto("/projects/platform/images");
  await page.getByRole("button", { name: "이미지 등록" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByText("파일", { exact: false }).first().click();
  await dialog.getByLabel("이미지 이름").fill("disk");
  await dialog.getByLabel("이미지 파일").setInputFiles({ name: "disk.raw", mimeType: "application/octet-stream", buffer: Buffer.alloc(1024) });
  await dialog.getByRole("button", { name: "등록", exact: true }).click();
  await expect(page.getByText("disk: 한 번에 올릴 수 있는 파일 수를 넘었습니다", { exact: false })).toBeVisible();
  await expect.poll(() => state.calls.at(-1)?.call).toBe("DELETE /projects/platform/images/platform-disk");
});

test("a file refused for too many changes says so, and that its image is still there", async ({ page }) => {
  await serve(page, minji, {
    "POST /projects/platform/images": (body) => ({ status: 201, data: { id: "platform-disk", name: body.name, scope: "project", status: "Uploading" } }),
    "DELETE /projects/platform/images/platform-disk": () => ({ status: 429, code: "TOO_MANY_CHANGES", retryAfter: 41 }),
  });
  await page.route("**/images/platform-disk/upload", (route) =>
    route.fulfill({ status: 429, headers: { "Retry-After": "42" }, json: { error: { code: "TOO_MANY_CHANGES", message: "too many" } } }),
  );
  await page.goto("/projects/platform/images");
  await page.getByRole("button", { name: "이미지 등록" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByText("파일", { exact: false }).first().click();
  await dialog.getByLabel("이미지 이름").fill("disk");
  await dialog.getByLabel("이미지 파일").setInputFiles({ name: "disk.raw", mimeType: "application/octet-stream", buffer: Buffer.alloc(1024) });
  await dialog.getByRole("button", { name: "등록", exact: true }).click();
  await expect(page.getByText("disk: 짧은 시간에 변경을 너무 많이 요청했습니다. 42초 뒤에", { exact: false })).toBeVisible();
  await expect(page.getByText("1개를 삭제하지 못했습니다 (disk)", { exact: false })).toBeVisible();
});

test("users: only disabled ones are deleted", async ({ page }) => {
  const state = await serve(page, admin, {
    "DELETE /admin/users/seoyeon": () => {
      state.users = state.users.filter((user) => user.id !== "seoyeon");
      return { status: 204 };
    },
  });
  await page.goto("/admin/users");
  const remove = page.getByRole("button", { name: "삭제", exact: true });
  await expect(remove).toBeDisabled();
  await page.getByLabel("이서연 선택").check();
  await page.getByLabel("최도현 선택").check();
  await expect(page.getByText("2명 선택됨")).toBeVisible();
  await remove.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("listitem").filter({ hasText: "최도현" })).toContainText("비활성화 안 됨 · 건너뜀");
  await expect(dialog.getByRole("heading")).toHaveText("사용자 2명 삭제");
  await shot(page, "users-delete");
  await dialog.getByRole("button", { name: "1명 삭제" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.getByText("이서연")).toHaveCount(0);
  expect(state.calls.map(({ call }) => call)).toEqual(["DELETE /admin/users/seoyeon"]);
  await expect(remove).toBeDisabled(); // nothing stays chosen
  await page.getByLabel("최도현 선택").check();
  await remove.click();
  await expect(dialog.getByRole("button", { name: "삭제할 항목 없음" })).toBeDisabled();
});

test("projects: only empty ones are deleted, and a refusal is told", async ({ page }) => {
  const state = await serve(page, admin, { "DELETE /admin/projects/data": () => ({ status: 409, code: "PROJECT_BUSY" }) });
  await page.goto("/admin/projects");
  const row = page.getByRole("row", { name: "Platform" });
  for (const text of ["10.25", "21 GiB", "340 GiB"]) {
    await expect(row).toContainText(text);
  }
  await page.getByLabel("보이는 프로젝트 모두 선택").check();
  await expect(page.getByText("2개 선택됨")).toBeVisible();
  const remove = page.getByRole("button", { name: "삭제", exact: true });
  await remove.click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("listitem").filter({ hasText: "Platform" })).toContainText("가상 머신 4, 컨테이너 2, 스냅샷 3, VPC 1, 플로팅 IP 1 남음 · 건너뜀");
  await expect(dialog).toContainText("삭제 중인 자원도 완전히 지워질 때까지 남은 것으로 셉니다.");
  await shot(page, "projects-delete");
  await dialog.getByRole("button", { name: "1개 삭제" }).click();
  await expect(page.getByRole("alert")).toContainText("1개를 삭제하지 못했습니다 (Data)");
  await shot(page, "projects-delete-failed");
  state.overrides["DELETE /admin/projects/data"] = () => ({ status: 409, code: "PROJECT_HAS_LEFTOVERS", leftovers: ["DataVolume root-1"] });
  await page.getByLabel("Data 선택").check();
  await remove.click();
  await dialog.getByRole("button", { name: "1개 삭제" }).click();
  await expect(page.getByRole("alert")).toContainText("자원이 남아 있습니다: DataVolume root-1");
  await page.getByLabel("Data 선택").check();
  state.overrides["DELETE /admin/projects/data"] = () => {
    state.projects = [platform];
    return { status: 204 };
  };
  await remove.click();
  await expect(page.getByRole("alert")).toHaveCount(0); // the last failure is gone
  await dialog.getByRole("button", { name: "1개 삭제" }).click();
  await expect(page.getByRole("link", { name: "Data" })).toHaveCount(0);
  expect(state.calls.map(({ call }) => call)).toEqual(Array(3).fill("DELETE /admin/projects/data"));
});

test("a project shows what it was given", async ({ page }) => {
  const state = await serve(page, admin);
  await page.goto("/admin/projects/platform");
  const usage = page.locator("section", { has: page.getByRole("heading", { name: "할당한 자원" }) });
  await expect(usage.locator("dd")).toHaveText(["10.25", "21 GiB", "340 GiB", "4", "2", "0", "3", "0", "1", "0", "1"]);
  await shot(page, "project-usage");
  state.overrides["GET /admin/projects/platform"] = () => ({ status: 200, data: { ...platform, contents: { ...platform.contents, kubernetesClusters: 2 } } });
  await page.reload();
  await expect(usage.locator("dd")).toHaveText(["10.25", "21 GiB", "340 GiB", "4", "2", "2", "0", "3", "0", "1", "0", "1"]);
  // Deleted meanwhile: the page does not go on showing it.
  state.overrides["GET /admin/projects/platform"] = () => ({ status: 404, code: "PROJECT_NOT_FOUND" });
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect(page.getByRole("alert")).toHaveText("프로젝트를 찾을 수 없습니다");
  await expect(usage).toHaveCount(0);
});

test("projects of an API that does not count yet are shown, and not deleted", async ({ page }) => {
  const old = { id: "platform", name: "Platform", description: "", createdAt, memberCount: 1, vmCount: 4, containerCount: 2 };
  await serve(page, admin, {
    "GET /admin/projects": () => ({ status: 200, data: [old] }),
    "GET /admin/projects/platform": () => ({ status: 200, data: old }),
  });
  await page.goto("/admin/projects");
  await expect(page.getByRole("row", { name: "Platform" }).locator("td.num")).toHaveText(["1", "—", "—", "—", "—", "—"]);
  await page.getByLabel("Platform 선택").check();
  await expect(page.getByText("1개 선택됨")).toBeVisible();
  await expect(page.getByRole("button", { name: "삭제", exact: true })).toBeDisabled();
  await page.getByRole("link", { name: "Platform" }).click();
  const usage = page.locator("section", { has: page.getByRole("heading", { name: "할당한 자원" }) });
  await expect(usage.locator("dd")).toHaveText(Array(11).fill("—"));
});
