import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The monitoring tab of a VM, with the API answered here: what is not known is never shown as 0.
test.use({ timezoneId: "Asia/Seoul", viewport: { width: 1440, height: 1000 } });

const MiB = 1024 ** 2;
const GiB = 1024 ** 3;
type State = "ok" | "off" | "unread";
const values = { cpuPercent: 40, memoryBytes: 1.5 * GiB, diskRead: 2 * MiB, diskWritten: 4 * MiB, netReceived: 512 * 1024, netSent: 100 * 1024 };
const none = { cpuPercent: null, memoryBytes: null, diskRead: null, diskWritten: null, netReceived: null, netSent: null };

// usage makes the steps up to 14:30 in Korea, one for each state.
function usage(states: State[], { step = 60, steps = 60, change = {} as Partial<Record<keyof typeof values, number | null>> } = {}) {
  const to = Date.parse("2026-12-28T05:30:00Z");
  const iso = (time: number) => new Date(time).toISOString();
  return {
    from: iso(to - steps * step * 1000), to: iso(to), stepSeconds: step,
    points: states.map((state, i) => ({ at: iso(to - (states.length - i) * step * 1000), state, ...(state === "ok" ? { ...values, ...change } : none) })),
  };
}
const stretch = (...parts: Array<[State, number]>) => parts.flatMap(([state, n]) => Array<State>(n).fill(state));

async function serve(page: Page, answer: (range: string, ask: number) => object | number, { monitoring = true, status = "Running" } = {}) {
  const asked: string[] = [];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname.replace("/api/v1", "").replace("/projects/p/", "");
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    switch (path) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: true, ...(monitoring ? { monitoring } : {}) } });
      case "/auth/me":
        return reply({ id: "minji", displayName: "Minji", role: "user", mustChangePassword: false });
      case "/projects":
        return reply([{ id: "p", name: "Platform" }]);
      case "vms/p-web":
        return reply({ virtualMachine: { id: "p-web", projectId: "p", name: "web", imageId: "i", machineTypeId: "small", subnetId: "", status, cpu: 2,
          createdAt: "2026-12-01T00:00:00Z", memoryBytes: 4 * GiB, rootDiskBytes: 10 * GiB }, runtimeStatus: status, failureReason: "", failureMessage: "",
          vmiPhase: "", vmiIp: "", nodeName: "", dataVolumePhase: "", dataVolumeStatus: "", pvcPhase: "", pvcCapacity: "", events: [], volumes: [], securityGroups: [] });
      case "vms/p-web/usage": {
        const range = url.searchParams.get("range") ?? "";
        asked.push(range);
        const data = answer(range, asked.length);
        return typeof data === "number" ? route.fulfill({ status: data, json: { error: { code: "VM_USAGE_UNAVAILABLE", message: "" } } }) : reply(data);
      }
    }
    return reply([]);
  });
  return asked;
}

const card = (page: Page, title: string) => page.locator(".card", { has: page.getByRole("heading", { name: title, exact: true }) });
const chart = (page: Page, title: string) => card(page, title).getByRole("img");

test("shows what the VM used, with gaps for when it was off or not read", async ({ page }) => {
  await serve(page, () => usage(stretch(["ok", 15], ["off", 12], ["ok", 13], ["unread", 10], ["ok", 10])));
  await page.goto("/projects/p/vms/p-web");
  await page.getByRole("tab", { name: "모니터링" }).click();
  await expect(page).toHaveURL(/\/monitoring$/);
  await expect(card(page, "CPU")).toContainText("40%2 vCPU 중");
  await expect(card(page, "메모리")).toContainText("1.5 GiB4 GiB 중");
  await expect(card(page, "디스크 입출력")).toContainText("2 MiB/s읽기4 MiB/s쓰기");
  await expect(card(page, "네트워크 입출력")).toContainText("512 KiB/s받음100 KiB/s보냄");
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/monitoring.png` });
  }
  for (const title of ["CPU", "메모리", "디스크 입출력", "네트워크 입출력"]) {
    await expect(chart(page, title).locator("[data-gap=off]")).toHaveText("꺼져 있음");
    await expect(chart(page, title).locator("[data-gap=unread]")).toHaveText("확인 안 됨");
    // Three stretches are three lines, none of which goes on through a gap.
    expect((await chart(page, title).locator("path.vm-usage-line").first().getAttribute("d"))!.split("M")).toHaveLength(4);
  }
  await expect(page.locator(".vm-usage-key")).toHaveText(["꺼져 있음", "확인 안 됨"]);
  // The second line of a chart differs in more than its colour.
  const dashes = chart(page, "디스크 입출력").locator("path.vm-usage-line");
  await expect(dashes.nth(0)).toHaveCSS("stroke-dasharray", "none");
  await expect(dashes.nth(1)).not.toHaveCSS("stroke-dasharray", "none");
  await expect(chart(page, "CPU")).toContainText("13:3013:4514:0014:1514:30");
});

test("shows the values of one time in all charts, by pointer and by keyboard", async ({ page }) => {
  await serve(page, () => usage(stretch(["ok", 30], ["off", 20], ["ok", 10])));
  await page.goto("/projects/p/vms/p-web/monitoring");
  const box = (await chart(page, "CPU").boundingBox())!;
  const at = (minute: number) => box.x + 72 + ((box.width - 82) * (minute + 0.5)) / 60;
  await page.mouse.move(at(10), box.y + 80);
  await expect(page.getByRole("status").filter({ hasText: "13:40" })).toHaveCount(4);
  await expect(card(page, "디스크 입출력").getByRole("status")).toHaveText("13:402 MiB/s읽기4 MiB/s쓰기");
  await page.mouse.move(at(35), box.y + 80);
  await expect(card(page, "네트워크 입출력").getByRole("status")).toHaveText("14:05꺼져 있음");
  await page.mouse.move(5, 5);
  await expect(card(page, "CPU").getByRole("status")).toHaveCount(0);

  await chart(page, "메모리").focus();
  await page.keyboard.press("ArrowLeft");
  await expect(card(page, "CPU").getByRole("status")).toHaveText("14:2940%");
  await page.keyboard.press("ArrowLeft");
  await expect(card(page, "메모리").getByRole("status")).toHaveText("14:281.5 GiB");
  await page.keyboard.press("Escape");
  await expect(card(page, "CPU").getByRole("status")).toHaveCount(0);
});

test("shows a day in averages, and the same as a table", async ({ page }) => {
  const asked = await serve(page, (range) => (range === "24h" ? usage(stretch(["ok", 280], ["off", 8]), { step: 300, steps: 288 }) : usage(stretch(["ok", 60]))));
  await page.goto("/projects/p/vms/p-web/monitoring");
  await expect(card(page, "CPU")).toContainText("40%");
  await page.getByText("24시간", { exact: true }).click();
  await expect(card(page, "CPU")).toContainText("—꺼져 있음");
  expect(asked).toContain("24h");
  await chart(page, "CPU").focus();
  await page.keyboard.press("ArrowRight");
  await expect(card(page, "CPU").getByRole("status")).toHaveText("14:25 ~ 14:30 평균꺼져 있음");
  await page.getByText("표", { exact: true }).click();
  const rows = page.locator("tbody tr");
  await expect(rows).toHaveCount(288);
  await expect(rows.first()).toHaveText("14:25 ~ 14:30꺼져 있음");
  await expect(rows.nth(8).locator("td")).toHaveText(["13:45 ~ 13:50", "40%", "1.5 GiB", "2 MiB/s", "4 MiB/s", "512 KiB/s", "100 KiB/s"]);
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/monitoring-table.png` });
  }
});

test("says that the guest does not tell its memory", async ({ page }) => {
  await serve(page, () => usage(stretch(["ok", 60]), { change: { memoryBytes: null } }));
  await page.goto("/projects/p/vms/p-web/monitoring");
  await expect(card(page, "메모리")).toContainText("가상 머신이 메모리 사용량을 알려 주지 않습니다");
  await expect(card(page, "메모리")).not.toContainText("0 ");
  await expect(card(page, "CPU")).toContainText("40%");
});

test("0 is shown as 0", async ({ page }) => {
  await serve(page, () => usage(stretch(["ok", 60]), { change: { cpuPercent: 0, diskRead: 0, diskWritten: 0 } }));
  await page.goto("/projects/p/vms/p-web/monitoring");
  await expect(card(page, "CPU")).toContainText("0%2 vCPU 중");
  await expect(card(page, "디스크 입출력")).toContainText("0 KiB/s읽기0 KiB/s쓰기");
});

test("a new VM has none yet, and one a few minutes old has its line at the end", async ({ page }) => {
  await serve(page, (_, ask) => usage(ask === 1 ? [] : stretch(["ok", 6])));
  await page.goto("/projects/p/vms/p-web/monitoring");
  await expect(page.getByText("아직 값이 없습니다")).toBeVisible();
  await page.reload();
  const line = (await chart(page, "CPU").locator("path.vm-usage-line").boundingBox())!;
  const box = (await chart(page, "CPU").boundingBox())!;
  expect(line.x).toBeGreaterThan(box.x + box.width * 0.85);
});

test("a failed read says so, and one that fails later leaves the charts", async ({ page }) => {
  await page.clock.install();
  let down = true;
  await serve(page, () => (down ? 500 : usage(stretch(["ok", 60]))));
  await page.goto("/projects/p/vms/p-web/monitoring");
  // In small steps: a long one would also end the page's other reads for taking too long.
  const until = async (count: number) => {
    for (let i = 0; i < 60 && (await page.locator(".alert").count()) !== count; i++) {
      await page.clock.runFor(2000);
    }
    await expect(page.locator(".alert")).toHaveCount(count);
  };
  await until(1);
  await expect(page.getByText("%")).toHaveCount(0);
  down = false;
  await until(0);
  await expect(card(page, "CPU")).toContainText("40%");
  down = true;
  await until(1);
  await expect(page.getByText("최신 상태를 불러오지 못했습니다")).toBeVisible();
  await expect(card(page, "CPU")).toContainText("40%");
});

test("an older API has no such tab", async ({ page }) => {
  const asked = await serve(page, () => usage([]), { monitoring: false });
  await page.goto("/projects/p/vms/p-web/monitoring");
  await expect(page.getByRole("tab", { name: "콘솔" })).toBeVisible();
  await expect(page.getByRole("tab", { name: "모니터링" })).toHaveCount(0);
  expect(asked).toEqual([]);
});
