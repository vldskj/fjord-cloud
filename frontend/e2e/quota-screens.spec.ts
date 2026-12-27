import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The limits of a project against a made-up API: where admins set them and where members meet them.

const GiB = 2 ** 30;
const createdAt = "2026-12-26T00:00:00Z";
const usage = {
  cpuMillis: 10500, memoryBytes: 21 * GiB, diskBytes: 340 * GiB, vms: 4, containers: 2, kubernetesClusters: 0, kubernetesWorkers: 0,
  snapshots: 3, snapshotBytes: 60 * GiB, imageBytes: 0, floatingIps: 1, backups: 2, backupBytes: 40 * GiB,
};
const contents = { vms: 4, containers: 2, volumes: 5, snapshots: 3, images: 0, networks: 1, loadBalancers: 0, floatingIps: 1, kubernetesClusters: 0 };

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
};

async function serve(page: Page, start: Record<string, number>, answers: Record<string, unknown> = {}, language = "ko") {
  const state = { quota: start, sent: [] as unknown[], refuse: undefined as unknown };
  await page.addInitScript((l) => window.localStorage.setItem("fjord-language", l), language);
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const call = `${request.method()} ${new URL(request.url()).pathname.replace("/api/v1", "")}`;
    const ok = (data: unknown) => route.fulfill({ json: { data } });
    const project = () => ({ id: "platform", name: "Platform", description: "", createdAt, memberCount: 1, cpuMillis: 10500, memoryBytes: 21 * GiB, diskBytes: 340 * GiB, contents, usage, quota: state.quota });
    if (request.method() !== "GET" && state.refuse) {
      return route.fulfill({ status: 409, json: { error: state.refuse } });
    }
    if (call in answers) {
      return ok(answers[call]);
    }
    switch (call) {
      case "GET /health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true, containers: true, snapshots: true } });
      case "GET /auth/me":
        return ok({ id: "admin", displayName: "Admin", role: "admin", mustChangePassword: false });
      case "GET /projects":
        return ok([project()]);
      case "GET /admin/projects/platform":
        return ok(project());
      case "PATCH /admin/projects/platform": {
        const body = request.postDataJSON() as { quota: Record<string, number> };
        state.sent.push(body);
        state.quota = body.quota;
        return ok(project());
      }
      case "GET /projects/platform/usage":
        return ok({ usage, quota: state.quota });
    }
    return ok([]);
  });
  return state;
}

test("an admin sets and removes limits", async ({ page }) => {
  const state = await serve(page, { cpuMillis: 16000, diskBytes: 300 * GiB, vms: 10 });
  await page.goto("/admin/projects/platform");
  const card = page.locator("section", { has: page.getByRole("heading", { name: "할당한 자원과 한도" }) });
  await expect(card.locator("dd")).toHaveText([
    "10.5 / 16", "21 GiB", "340 GiB / 300 GiB 한도 초과", "4 / 10", "2", "3", "60 GiB", "0 GiB", "1", "2", "40 GiB", "5", "0", "1", "0",
  ]);
  await shot(page, "quota-detail");
  await card.getByRole("button", { name: "한도 수정" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByLabel("vCPU")).toHaveValue("16");
  await expect(dialog.getByLabel("디스크 (GiB)")).toHaveValue("300");
  await expect(dialog.getByLabel("컨테이너")).toHaveValue("");
  await shot(page, "quota-dialog");
  const save = dialog.getByRole("button", { name: "저장" });
  for (const [label, bad] of [["가상 머신", "1.5"], ["가상 머신", "-1"], ["메모리 (GiB)", "많이"], ["메모리 (GiB)", "1e30"], ["메모리 (GiB)", "0x10"], ["vCPU", "0.0004"], ["디스크 (GiB)", "8388608"]]) {
    const before = await dialog.getByLabel(label).inputValue();
    await dialog.getByLabel(label).fill(bad);
    await expect(save).toBeDisabled();
    await dialog.getByLabel(label).fill(before);
  }
  await dialog.getByLabel("vCPU").fill("0.5");
  await dialog.getByLabel("디스크 (GiB)").fill("");
  await dialog.getByLabel("컨테이너").fill("0");
  await dialog.getByLabel("쿠버네티스 워커").fill("5");
  // Another admin's change, loaded meanwhile, does not change what this dialog shows and saves.
  state.quota = { cpuMillis: 16000 };
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect(card.locator("dd").nth(3)).toHaveText("4");
  await save.click();
  await expect(dialog).toHaveCount(0);
  expect(state.sent).toEqual([{ quota: { cpuMillis: 500, vms: 10, containers: 0, kubernetesWorkers: 5 } }]);
  await expect(card.locator("dd").first()).toHaveText("10.5 / 0.5 한도 초과");
});

test("members see the limits on the dashboard", async ({ page }) => {
  const state = await serve(page, {});
  await page.goto("/projects/platform");
  await expect(page.getByText("한도 없음")).toBeVisible();
  await expect(page.getByRole("heading", { name: "할당한 자원과 한도" })).toHaveCount(0);
  state.quota = { memoryBytes: 32 * GiB, floatingIps: 2 };
  await page.reload();
  const limits = page.locator(".quota-section");
  await expect(limits.locator("dt")).toHaveText(["메모리", "플로팅 IP"]);
  await expect(limits.locator("dd")).toHaveText(["21 GiB / 32 GiB", "1 / 2"]);
  await expect(page.getByText("한도 없음")).toHaveCount(0);
  await shot(page, "quota-dashboard");
});

test("a new VM that does not fit is told before it is asked for", async ({ page }) => {
  await serve(page, { cpuMillis: 12000, diskBytes: 1000 * GiB, vms: 10 }, {
    "GET /machine-types": [
      { id: "small", name: "Small", cpu: 1, memoryBytes: GiB, rootDiskBytes: 10 * GiB, enabled: true },
      { id: "large", name: "Large", cpu: 4, memoryBytes: GiB, rootDiskBytes: 10 * GiB, enabled: true },
    ],
  });
  await page.goto("/projects/platform/vms/new");
  await page.getByRole("radio", { name: /Small/ }).check({ force: true });
  await expect(page.getByText("프로젝트 한도를 넘습니다")).toHaveCount(0);
  await page.getByRole("radio", { name: /Large/ }).check({ force: true });
  await expect(page.getByRole("alert").or(page.getByText("프로젝트 한도를 넘습니다")).first()).toContainText("vCPU 한도 12 중 10.5 사용, 4 더 필요");
  await shot(page, "quota-vm");
});

test("the ISOs that a VM gets a copy of count as its disk", async ({ page }) => {
  const iso = { projectId: "platform", osType: "windows", sourceUrl: "", status: "Ready", createdAt, scope: "project", cacheStatus: "Ready", sourceKind: "upload", format: "iso", firmware: "bios" };
  await serve(page, { diskBytes: 351 * GiB }, {
    "GET /machine-types": [{ id: "small", name: "Small", cpu: 1, memoryBytes: GiB, rootDiskBytes: 10 * GiB, enabled: true }],
    "GET /projects/platform/images": [{ ...iso, id: "win", name: "win", minRootDiskBytes: 5.2 * GiB }],
  });
  await page.goto("/projects/platform/vms/new");
  await page.getByText("ISO에서 설치").click();
  await page.getByRole("radio", { name: /Small/ }).check({ force: true });
  await expect(page.getByText("프로젝트 한도를 넘습니다")).toContainText("디스크 한도 351 GiB 중 340 GiB 사용, 16 GiB 더 필요");
});

for (const [language, text] of [
  ["ko", "프로젝트 한도를 넘습니다: 디스크 한도 300 GiB 중 290 GiB 사용, 20 GiB 더 필요"],
  ["en", "Over the project's quota: Disk: 290 GiB of 300 GiB used, 20 GiB more needed"],
]) {
  test(`a refusal says which limit it was (${language})`, async ({ page }) => {
    const state = await serve(page, {}, {}, language);
    state.refuse = { code: "QUOTA_EXCEEDED", message: "over", exceeded: [{ resource: "diskBytes", requested: 20 * GiB, used: 290 * GiB, limit: 300 * GiB }] };
    await page.goto("/projects/platform/volumes");
    await page.getByRole("button", { name: language === "ko" ? "볼륨 만들기" : "Create volume" }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByLabel(language === "ko" ? "이름" : "Name").fill("data");
    await dialog.getByRole("button", { name: language === "ko" ? "만들기" : "Create" }).click();
    await expect(dialog.getByRole("alert")).toHaveText(text);
  });
}

test("a console with an API from before quotas goes on", async ({ page }) => {
  await serve(page, {});
  await page.route("**/api/v1/projects/platform/usage", (route) => route.fulfill({ status: 404, body: "404 page not found" }));
  await page.goto("/projects/platform");
  await expect(page.locator(".usage-value").first()).toHaveText("0");
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.getByText("한도 없음")).toHaveCount(0);
});
