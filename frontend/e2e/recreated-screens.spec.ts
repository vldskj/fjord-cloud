import { expect, test } from "@playwright/test";

// A VM that is deleted and made again under the same name has the same ID. What is confirmed is the one that was in sight.
test("deleting and stopping mean the VM that was in sight, also when another takes its place meanwhile", async ({ page }) => {
  const first = "2026-12-27T01:02:03.456789+09:00";
  const vm = { id: "p-web", projectId: "p", name: "web", status: "Running", imageId: "", subnetId: "", createdAt: first, cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 30, osType: "linux", firmware: "bios" };
  const asked: Array<string | null> = [];
  let lists = 0;
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const url = new URL(route.request().url());
    const ok = (data: unknown) => route.fulfill({ json: { data } });
    if (route.request().method() !== "GET") {
      asked.push(url.searchParams.get("createdAt"));
      return route.fulfill({ status: 409, json: { error: { code: "RECREATED", message: "it was deleted and made again" } } });
    }
    switch (url.pathname.replace("/api/v1", "")) {
      case "/health":
        return route.fulfill({ json: { status: "ok" } });
      case "/auth/me":
        return ok({ id: "jun", displayName: "Jun", role: "user", mustChangePassword: false });
      case "/projects":
        return ok([{ id: "p", name: "P", description: "", createdAt: first }]);
      case "/projects/p/vms":
        lists++;
        return ok([vm]);
      case "/projects/p/vms/p-web":
        lists++;
        return ok({ virtualMachine: vm, runtimeStatus: "Running", events: [] });
    }
    return ok([]);
  });
  const dialog = page.getByRole("dialog");
  const swap = async () => {
    vm.createdAt = "2026-12-27T02:00:00Z";
    const before = lists;
    await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
    await expect.poll(() => lists, { timeout: 30_000 }).toBeGreaterThan(before);
  };

  await page.goto("/projects/p/vms");
  await page.getByRole("row", { name: /web/ }).getByRole("checkbox").check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: /삭제/ }).click();
  await swap();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect(page.getByText("새것은 그대로 두었습니다")).toBeVisible();

  vm.createdAt = first;
  await page.goto("/projects/p/vms/p-web");
  await page.getByRole("button", { name: "삭제" }).click();
  await swap();
  await dialog.getByRole("button", { name: /삭제/ }).last().click();
  await expect(page.getByText("새것은 그대로 두었습니다")).toBeVisible();

  const before = asked.length;
  for (const [button, confirm] of [["중지", "중지"], ["다시 시작", "다시 시작"]]) {
    vm.createdAt = first;
    await page.goto("/projects/p/vms/p-web");
    await page.getByRole("button", { name: button, exact: true }).click();
    await swap();
    await dialog.getByRole("button", { name: confirm, exact: true }).click();
    await expect(page.getByText("새것은 그대로 두었습니다")).toBeVisible();
  }
  vm.createdAt = first;
  await page.goto("/projects/p/vms");
  await page.getByRole("row", { name: /web/ }).getByRole("checkbox").check();
  await page.getByRole("button", { name: "작업" }).click();
  await page.getByRole("menuitem", { name: "중지" }).click();
  await swap();
  await dialog.getByRole("button", { name: "중지", exact: true }).click();
  await expect(page.getByText("새것은 그대로 두었습니다")).toBeVisible();
  expect(asked.length).toBe(before + 3);
  expect(asked.every((createdAt) => createdAt === first)).toBe(true);
  expect(asked.length).toBeGreaterThanOrEqual(2);
});
