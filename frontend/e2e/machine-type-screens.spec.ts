import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The machine types that admins keep, against a made-up API: one that something uses is neither deleted nor resized.
const type = (id: string, vmCount: number, kubernetesClusterCount: number) => ({
  id, name: id, cpu: 2, memoryBytes: 4 * 1024 ** 3, rootDiskBytes: 40 * 1024 ** 3, enabled: true, vmCount, kubernetesClusterCount,
});

async function serve(page: Page, types: ReturnType<typeof type>[], kubernetes: boolean) {
  const calls: string[] = [];
  await page.addInitScript(() => {
    window.localStorage.setItem("fjord-language", "ko");
  });
  await page.route("**/api/v1/**", async (route) => {
    const request = route.request();
    const call = `${request.method()} ${new URL(request.url()).pathname.replace("/api/v1", "")}`;
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    if (request.method() !== "GET") {
      calls.push(call);
      return route.fulfill({ status: 204 });
    }
    switch (call) {
      case "GET /health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true, kubernetes } });
      case "GET /auth/me":
        return reply({ id: "admin", displayName: "관리자", role: "admin", mustChangePassword: false });
      case "GET /projects":
        return reply([{ id: "p", name: "Platform" }]);
      case "GET /admin/machine-types":
        return reply(types);
      case "GET /machine-types/custom":
        return reply({ enabled: false, maxCpu: 8, maxMemoryBytes: 16 * 1024 ** 3, maxRootDiskBytes: 100 * 1024 ** 3 });
    }
    return reply([]);
  });
  await page.goto("/admin/machine-types");
  return calls;
}

test("a machine type that only clusters use is kept", async ({ page }) => {
  const calls = await serve(page, [type("free", 0, 0), type("workers", 0, 2), type("both", 3, 1)], true);
  await expect(page.locator("th", { hasText: "쓰는 클러스터" })).toBeVisible();
  await page.getByRole("checkbox", { name: "모두 선택" }).check();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("쓰는 곳이 있는 머신 타입은 건너뜁니다")).toBeVisible();
  await expect(dialog.getByText("가상 머신 3대가 사용 · 클러스터 1개가 사용")).toBeVisible();
  await expect(dialog.getByText("클러스터 2개가 사용")).toBeVisible();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/machine-types.png`, fullPage: true });
  }
  await dialog.getByRole("button", { name: "삭제" }).click();
  await expect(dialog).toBeHidden();
  expect(calls).toEqual(["DELETE /admin/machine-types/free"]);

  await page.getByRole("button", { name: "workers 수정" }).click();
  await expect(page.getByText("이 머신 타입을 쓰는 곳이 있어 이름과 표시 여부만 바꿀 수 있습니다.")).toBeVisible();
  await expect(page.getByRole("dialog").getByLabel("vCPU")).toBeDisabled();
});

test("without Kubernetes the list says nothing of clusters, unless some are left", async ({ page }) => {
  await serve(page, [type("free", 0, 0)], false);
  await expect(page.locator("td", { hasText: "free" }).first()).toBeVisible();
  await expect(page.locator("th", { hasText: "쓰는 클러스터" })).toBeHidden();
  await page.unrouteAll();
  await serve(page, [type("workers", 0, 1)], false);
  await expect(page.locator("th", { hasText: "쓰는 클러스터" })).toBeVisible();
});
