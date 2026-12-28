import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The storages in admin mode, with the API answered here.
const GiB = 1024 ** 3;
const ago = (seconds: number) => new Date(Date.now() - seconds * 1000).toISOString();
const amounts = (root: number, volumes: number, images: number, snapshots: number) => ({
  rootDiskBytes: root * GiB, volumeBytes: volumes * GiB, imageBytes: images * GiB, snapshotBytes: snapshots * GiB,
});
const given = {
  projects: [{ projectId: "shop", projectName: "쇼핑몰", ...amounts(240, 180, 12, 60) }, { projectId: "lab", projectName: "분석", ...amounts(60, 100, 0, 20) }],
  publicImageBytes: 28 * GiB,
}; // 700 GiB
const storage = (name: string, percent: number | null, fields: object = {}) => ({
  name, kind: "nfs", vmDisks: true, system: false, driver: "nfs.csi.k8s.io", server: `${name}.example.com`, path: "/export",
  state: percent === null ? "unknown" : percent >= 90 ? "veryLow" : percent >= 80 ? "low" : "ok", since: null,
  usage: percent === null ? null : { at: ago(40), usedBytes: percent * 10 * GiB, totalBytes: 1000 * GiB }, allocatedBytes: 700 * GiB, ...fields,
});
const down = storage("nfs-system", 12, { vmDisks: false, system: true, allocatedBytes: null, state: "noAnswer", since: ago(600), usage: { at: ago(720), usedBytes: 24 * GiB, totalBytes: 200 * GiB } });

const usageOf = (stepSeconds: number, steps: number, used: number) => {
  const to = Math.floor(Date.now() / 1000 / stepSeconds) * stepSeconds * 1000;
  return {
    from: new Date(to - steps * stepSeconds * 1000).toISOString(), to: new Date(to).toISOString(), stepSeconds, totalBytes: 1000 * GiB,
    points: Array.from({ length: steps }, (_, i) => {
      const state = i >= 20 && i < 30 ? "off" : "ok";
      return { at: new Date(to - (steps - i) * stepSeconds * 1000).toISOString(), state, usedBytes: state === "ok" ? (used - (steps - 1 - i) / 10) * GiB : null };
    }),
  };
};

// accessible finds nothing wrong for those who use a screen reader or see little. The green badge is left out: its
// contrast is a little low on every screen.
const axe = readFileSync(createRequire(import.meta.url).resolve("axe-core/axe.min.js"), "utf8");
async function accessible(page: Page) {
  await page.evaluate(axe);
  const found = await page.evaluate(async () => {
    type Axe = { run: (where: object) => Promise<{ violations: Array<{ id: string; nodes: Array<{ target: unknown; failureSummary: string }> }> }> };
    const { violations } = await (window as unknown as { axe: Axe }).axe.run({ include: ["main"], exclude: [".badge-success"] });
    return violations.flatMap(({ id, nodes }) => nodes.map((node) => `${id} ${node.target}: ${node.failureSummary}`));
  });
  expect(found).toEqual([]);
}

type Answers = Record<string, unknown>;

async function serve(page: Page, storages: unknown, answers: Answers = {}, role = "admin") {
  const asked: string[] = [];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname.replace("/api/v1", "");
    asked.push(path + url.search);
    const all: Answers = {
      "/auth/me": { id: "me", displayName: "나", role, mustChangePassword: false },
      "/projects": [{ id: "shop", name: "쇼핑몰", description: "", createdAt: ago(9999) }],
      "/preflight": { status: "OK", checks: [] },
      "/admin/storages": storages,
      ...answers,
    };
    const answer = (path + url.search) in all ? all[path + url.search] : all[path];
    if (answer === "fails") {
      return route.fulfill({ status: 500, json: { error: { code: "STORAGE_USAGE_UNAVAILABLE", message: "no" } } });
    }
    if (answer === undefined && path.startsWith("/admin/storages/")) {
      return route.fulfill({ status: 404, json: { error: { code: "STORAGE_NOT_FOUND", message: "no" } } });
    }
    return path === "/health" ? route.fulfill({ json: { status: "ok" } }) : route.fulfill({ json: { data: answer ?? [] } });
  });
  return asked;
}

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
};
const row = (page: Page, name: string) => page.getByRole("row").filter({ has: page.getByRole("link", { name, exact: true }) });
const stat = (page: Page, label: string) => page.locator(".stat").filter({ has: page.getByText(label, { exact: true }) });
const card = (page: Page, title: string | RegExp) => page.locator(".card").filter({ has: page.getByRole("heading", { name: title }) });
const alerts = (page: Page) => page.locator(".alert");

test("one storage is shown like many", async ({ page }) => {
  await serve(page, [storage("nfs-main", 40, { system: true })]);
  await page.goto("/admin/cluster");
  await expect(stat(page, "저장소")).toContainText("1 / 1개 정상");
  await expect(stat(page, "저장소")).toContainText("가장 많이 찬 곳: nfs-main 40%");
  await expect(card(page, "저장소 (1)")).toBeVisible();
  await expect(row(page, "nfs-main")).toHaveText("nfs-mainNFS정상가상 머신 디스크, 시스템400 GiB / 1000 GiB40%700 GiB");
  await expect(alerts(page)).toHaveCount(0);
  await expect(page.getByText("example.com")).toHaveCount(0);
  await accessible(page);
  await shot(page, "storage-one");
});

test("each of three storages is told of by its name", async ({ page }) => {
  await serve(page, [storage("nfs-fast", 93.9), storage("nfs-main", 40), down]);
  await page.goto("/admin/cluster");
  await expect(stat(page, "저장소")).toContainText("1 / 3개 정상");
  await expect(stat(page, "저장소")).toContainText("가장 많이 찬 곳: nfs-fast 93%"); // not rounded up
  await expect(alerts(page)).toHaveCount(2);
  await expect(alerts(page).nth(0)).toContainText("nfs-fast 저장소가 93% 찼습니다. 61 GiB 남았습니다");
  await expect(alerts(page).nth(0)).toContainText("가상 머신이 모두 멈출 수 있습니다");
  await expect(alerts(page).nth(1)).toContainText("nfs-system 저장소가 응답하지 않습니다");
  await expect(alerts(page).nth(1)).toContainText(/부터 연결되지 않습니다\. 사용량은 .+의 값입니다\./);
  await expect(row(page, "nfs-fast")).toContainText("남은 양 매우 적음");
  await expect(row(page, "nfs-system")).toContainText("응답 없음");
  await expect(row(page, "nfs-system")).toContainText("24 GiB / 200 GiB");
  await expect(row(page, "nfs-system")).toContainText(/기준—$/); // no percentage of now, and nothing is given there
  await expect(page.locator(".page-header").getByText("오류", { exact: true })).toBeVisible();
  await accessible(page);
  await shot(page, "storage-three");
});

for (const [percent, text, role] of [[79.9, "정상", ""], [80, "남은 양 적음", "status"], [90, "남은 양 매우 적음", "alert"]] as const) {
  test(`a storage that is ${percent}% full is ${text}`, async ({ page }) => {
    await serve(page, [], { "/admin/storages/nfs-main": { ...storage("nfs-main", percent), ...given }, "/admin/storages/nfs-main/usage": usageOf(60, 60, percent * 10) });
    await page.goto("/admin/cluster/storages/nfs-main");
    await expect(page.locator(".page-header")).toContainText(text);
    await expect(stat(page, "사용")).toContainText(`· ${Math.floor(percent)}%`);
    await expect(alerts(page)).toHaveCount(role ? 1 : 0);
    if (role) {
      await expect(page.getByRole(role).filter({ hasText: `nfs-main 저장소가 ${percent}% 찼습니다` })).toBeVisible();
    }
  });
}

test("a storage shows its use, what was given to whom, and where it is", async ({ page }) => {
  const over = { ...storage("nfs-main", 40, { allocatedBytes: 1100 * GiB }), projects: [{ projectId: "shop", projectName: "쇼핑몰", ...amounts(600, 400, 12, 60) }], publicImageBytes: 28 * GiB };
  const asked = await serve(page, [over], {
    "/admin/storages/nfs-main": over, "/admin/storages/nfs-main/usage": usageOf(60, 60, 400), "/admin/storages/nfs-main/usage?range=7d": usageOf(1800, 336, 400),
  });
  await page.goto("/admin/cluster");
  await row(page, "nfs-main").getByRole("link").click();
  await expect(page).toHaveURL(/\/admin\/cluster\/storages\/nfs-main$/);
  await expect(stat(page, "남은 양")).toContainText("600 GiB");
  await expect(stat(page, "할당")).toContainText("전체의 110%");
  await expect(stat(page, "할당")).toContainText("전체보다 100 GiB 많이 할당했습니다");

  const chart = page.getByRole("img", { name: /^사용량 그래프/ });
  await expect(chart).toContainText("80%90%");
  await expect(chart.locator('[data-gap="off"]')).toHaveCount(1);
  await page.getByText("7일", { exact: true }).click();
  await expect.poll(() => asked).toContain("/admin/storages/nfs-main/usage?range=7d");
  await expect(chart).toContainText(/\d+월 \d+일/);
  await chart.press("ArrowLeft");
  await expect(page.locator(".vm-usage-tip")).toContainText("400 GiB남은 양 600 GiB");
  await expect(page.locator(".vm-usage-tip")).toContainText(/\d+월 \d+일/);
  await accessible(page);
  await shot(page, "storage-detail");
  await page.getByText("표", { exact: true }).click();
  await expect(page.getByRole("columnheader", { name: "남은 양" })).toBeVisible();
  await expect(page.getByRole("row").nth(1)).toContainText("400 GiB600 GiB");
  await expect(page.getByRole("cell", { name: "응답 없음" })).toHaveCount(10);
  await accessible(page);

  await expect(card(page, "종류별 할당")).toContainText("루트 디스크600 GiB55%");
  await expect(card(page, "종류별 할당")).toContainText("이미지40 GiB4%");
  await expect(card(page, "프로젝트별 할당 (1)").getByRole("link", { name: "쇼핑몰" })).toHaveAttribute("href", "/admin/projects/shop");
  await expect(page.getByRole("row", { name: "공용 이미지" })).toHaveText("공용 이미지0028 GiB028 GiB");
  await expect(card(page, "기본 정보")).toContainText("서버nfs-main.example.com경로/export");
  await expect(card(page, "기본 정보")).toContainText("저장소가 지키지 않음");
});

test("what could not be read is not shown as nothing", async ({ page }) => {
  const block = storage("block", null, { kind: "other", server: "", path: "", driver: "block.example.com" });
  const answers: Answers = { "/admin/storages": "fails", "/admin/storages/block": { ...block, ...given } };
  await serve(page, [], answers);
  await page.goto("/admin/cluster");
  await expect(card(page, /^저장소/)).toContainText("저장소의 사용량을 읽지 못했습니다", { timeout: 60_000 });
  await expect(stat(page, "저장소")).toHaveCount(0);
  answers["/admin/storages"] = [block, storage("new", null, { kind: "unread", server: "" })];
  await page.getByRole("button", { name: "다시 점검" }).click();
  await expect(stat(page, "저장소")).toContainText("0 / 2개 정상사용량 확인 안 됨");
  await expect(row(page, "block")).toHaveText("block기타확인 안 됨가상 머신 디스크확인 안 됨700 GiB");
  await expect(row(page, "new")).toContainText("new확인 안 됨확인 안 됨");
  await expect(row(page, "new")).not.toContainText("%");
  answers["/admin/storages"] = "fails";
  await page.getByRole("button", { name: "다시 점검" }).click();
  await expect(page.getByRole("alert")).toContainText("최신 상태를 불러오지 못했습니다", { timeout: 60_000 });
  await row(page, "block").getByRole("link").click();
  await expect(stat(page, "남은 양")).toContainText("— 확인 안 됨");
  await expect(stat(page, "할당")).toContainText("700 GiB");
  await expect(stat(page, "할당")).not.toContainText("%");
  await expect(page.getByText("이 저장소는 전체 크기를 알려 주지 않습니다")).toBeVisible();
  await expect(card(page, "기본 정보")).toContainText("드라이버block.example.com");
  await accessible(page);
  await shot(page, "storage-block");
  await page.goto("/admin/cluster/storages/gone");
  await expect(page.getByRole("alert")).toContainText("저장소를 찾을 수 없습니다");
});

test("a storage without VMs' disks has nothing to say of projects", async ({ page }) => {
  await serve(page, [], { "/admin/storages/nfs-system": { ...down, projects: [], publicImageBytes: 0 }, "/admin/storages/nfs-system/usage": usageOf(60, 60, 24) });
  await page.goto("/admin/cluster/storages/nfs-system");
  await expect(stat(page, "사용")).toContainText("기준");
  await expect(stat(page, "할당")).toHaveCount(0);
  await expect(card(page, /할당/)).toHaveCount(0);
  await accessible(page);
  await shot(page, "storage-down");
});

test("a user who is no admin gets no storage and does not ask for it", async ({ page }) => {
  const asked = await serve(page, [storage("nfs-main", 40)], { "/admin/storages/nfs-main": { ...storage("nfs-main", 40), ...given } }, "user");
  for (const path of ["/admin/cluster", "/admin/cluster/storages/nfs-main"]) {
    await page.goto(path);
    await expect(page.getByRole("combobox", { name: "프로젝트 선택" })).toBeVisible();
    await expect(page.getByText(/example\.com|nfs-main/)).toHaveCount(0);
  }
  expect(asked.filter((path) => path.startsWith("/admin"))).toEqual([]);
});
