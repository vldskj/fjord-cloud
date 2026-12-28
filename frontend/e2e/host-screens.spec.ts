import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The hosts in admin mode, with the API answered here.
const GiB = 1024 ** 3;
const ago = (seconds: number) => new Date(Date.now() - seconds * 1000).toISOString();
const host = (name: string, fields: object = {}) => ({
  name, status: "Ready", heardAt: ago(3), cordoned: false, memoryPressure: false, diskPressure: false, cores: 16, memoryBytes: 30 * GiB,
  os: "Rocky Linux 9.8", kubernetesVersion: "v1.37.2", load: { vms: 2, vcpus: 22, memoryBytes: 20 * GiB }, freeMemoryBytes: 9 * GiB,
  usage: { at: ago(40), cpuPercent: 34.6, memoryBytes: 12 * GiB, memoryTotalBytes: 31 * GiB, diskBytes: 45 * GiB, diskTotalBytes: 100 * GiB }, ...fields,
});
const nothing = { vms: 0, vcpus: 0, memoryBytes: 0 };
const small = { cores: 4, memoryBytes: 7.5 * GiB, load: nothing, freeMemoryBytes: 0 };
const normal = [
  host("host-1"),
  host("host-2", { load: { vms: 1, vcpus: 6, memoryBytes: 9 * GiB }, freeMemoryBytes: 20 * GiB }),
  host("host-3", { ...small, whyNoVms: "NoKVM" }),
  host("control-1", { ...small, whyNoVms: "ControlPlane" }),
];
const vm = (id: string, fields: object = {}) => ({ id, name: id, projectId: "platform", projectName: "Platform", status: "Running", vcpus: 2, memoryBytes: 4 * GiB, ...fields });

// An hour of what a host used: ten minutes without an answer, five that nobody read.
const usageOf = (minutes: number) => {
  const to = Math.floor(Date.now() / 60000) * 60000 - 120000;
  return {
    from: new Date(to - 3600000).toISOString(), to: new Date(to).toISOString(), stepSeconds: 60, memoryTotalBytes: 31 * GiB, diskTotalBytes: 100 * GiB,
    points: Array.from({ length: minutes }, (_, i) => {
      const state = i >= 20 && i < 30 ? "off" : i >= 40 && i < 45 ? "unread" : "ok";
      const known = <T,>(value: T) => (state === "ok" ? value : null);
      return { at: new Date(to - (minutes - i) * 60000).toISOString(), state, cpuPercent: known(30 + 10 * Math.sin(i / 5)), memoryBytes: known((12 + i / 20) * GiB), diskBytes: known(45 * GiB) };
    }),
  };
};

type Answers = Record<string, unknown>;

async function serve(page: Page, answers: Answers, role = "admin") {
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (answers[path] === "fails") {
      return route.fulfill({ status: 503, json: { error: { code: "HOSTS_UNAVAILABLE", message: "no" } } });
    }
    const all: Answers = {
      "/auth/me": { id: "me", displayName: "나", role, mustChangePassword: false },
      "/projects": [{ id: "platform", name: "Platform", description: "", createdAt: ago(9999) }],
      "/preflight": { status: "OK", checks: [{ name: "hosts", status: "OK", message: "Hosts that can run VMs: 2 of 4" }] },
      "/admin/storage": { at: ago(40), usedBytes: 24 * GiB, totalBytes: 1024 * GiB },
      ...answers,
    };
    return path === "/health" ? route.fulfill({ json: { status: "ok" } }) : route.fulfill({ json: { data: path in all ? all[path] : [] } });
  });
}

const shot = async (page: Page, name: string) => {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
};
const row = (page: Page, name: string) => page.getByRole("row").filter({ has: page.getByRole("link", { name, exact: true }) });
const stat = (page: Page, label: string) => page.locator(".stat").filter({ has: page.getByText(label, { exact: true }) });

test("the cluster shows its hosts and what is left on those that run VMs", async ({ page }) => {
  await serve(page, { "/admin/hosts": normal });
  await page.goto("/admin/cluster");
  await expect(stat(page, "호스트")).toContainText("4 / 4개 정상");
  await expect(stat(page, "호스트")).toContainText("가상 머신을 실행할 수 있는 호스트 2개");
  await expect(stat(page, "CPU 할당")).toContainText("28 vCPU");
  await expect(stat(page, "CPU 할당")).toContainText("코어 32개");
  await expect(stat(page, "할당 가능한 메모리")).toContainText("29 GiB");
  await expect(stat(page, "할당 가능한 메모리")).toContainText("가상 머신 하나에 최대 20 GiB");
  await expect(row(page, "host-1")).toContainText("할당 20 GiB / 30 GiB");
  await expect(row(page, "host-1")).toContainText("사용 12 GiB / 31 GiB");
  await expect(row(page, "host-1")).toContainText("사용 35%할당 22 vCPU · 코어 16개");
  await expect(row(page, "host-1")).toContainText("사용 45 GiB / 100 GiB");
  await expect(stat(page, "저장소 남은 양")).toContainText("1000 GiB");
  await expect(row(page, "host-1")).toContainText("가능");
  await expect(row(page, "host-3")).toContainText("KVM 장치 없음");
  await expect(row(page, "control-1")).toContainText("클러스터 관리용");
  await expect(page.getByRole("alert")).toHaveCount(0);
  await shot(page, "hosts");
});

test("a host that does not answer stands out, and nothing is said of its VMs", async ({ page }) => {
  const off = host("host-2", { status: "NoAnswer", whyNoVms: "NoAnswer", heardAt: ago(50 * 3600), freeMemoryBytes: 0, load: { vms: 1, vcpus: 6, memoryBytes: 9 * GiB } });
  await serve(page, {
    "/admin/hosts": [normal[0], off, ...normal.slice(2)],
    "/admin/hosts/host-2/usage": usageOf(60),
    "/admin/hosts/host-2": { ...off, virtualMachines: [vm("api-1", { status: "Unknown" })] },
  });
  await page.goto("/admin/cluster");
  await expect(page.getByRole("alert")).toContainText("host-2: 응답 없음");
  await expect(page.getByRole("alert")).toContainText("이 호스트의 가상 머신 1개는 상태를 확인할 수 없습니다.");
  await expect(stat(page, "호스트")).toContainText("3 / 4개 정상");
  await expect(stat(page, "할당 가능한 메모리")).toContainText("최대 9 GiB");
  await shot(page, "hosts-down");
  await row(page, "host-2").getByRole("link").click();
  await expect(page).toHaveURL(/\/admin\/cluster\/hosts\/host-2$/);
  await expect(row(page, "api-1")).toContainText("확인 안 됨");
  await expect(page.getByText("불가 (응답 없음)")).toBeVisible();
  await shot(page, "host-down");
});

test("a host shows what runs on it", async ({ page }) => {
  const cordoned = host("host-1", { cordoned: true, diskPressure: true, whyNoVms: "Cordoned" });
  await serve(page, {
    "/admin/hosts/host-1/usage": usageOf(60),
    "/admin/hosts/host-1": {
      ...cordoned,
      virtualMachines: [vm("platform-web", { name: "web" }), vm("shop-w1", { name: "shop", clusterId: "k1" }), vm("stray", { projectName: "" })],
    },
  });
  await page.goto("/admin/cluster/hosts/host-1");
  await expect(page.getByText("예약 중지", { exact: true })).toBeVisible();
  await expect(page.getByText("디스크 부족")).toBeVisible();
  await expect(page.getByRole("link", { name: "web" })).toHaveAttribute("href", "/projects/platform/vms/platform-web");
  await expect(page.getByRole("link", { name: "shop" })).toHaveAttribute("href", "/projects/platform/kubernetes/k1");
  await expect(page.getByRole("link", { name: "stray" })).toHaveCount(0);
  await expect(page.getByRole("cell", { name: "stray" })).toBeVisible();
  await expect(page.getByText("불가 (예약 중지)")).toBeVisible();
  await shot(page, "host");
});

test("what could not be read is not shown as nothing", async ({ page }) => {
  const answers: Answers = { "/admin/hosts": "fails", "/admin/hosts/host-1/usage": usageOf(0), "/admin/hosts/host-1": { ...host("host-1"), load: undefined, virtualMachines: [], virtualMachinesUnread: true } };
  await serve(page, answers);
  await page.goto("/admin/cluster");
  await expect(page.getByRole("alert")).toContainText("클러스터에서 호스트를 읽지 못했습니다", { timeout: 60_000 });
  await expect(page.getByText("Hosts that can run VMs: 2 of 4")).toBeVisible(); // the checks are there without them
  await expect(page.locator(".stat")).toHaveCount(0);
  answers["/admin/hosts"] = normal.map((h) => ({ ...h, load: undefined, usage: undefined, freeMemoryBytes: 0 }));
  answers["/admin/storage"] = null;
  await page.getByRole("button", { name: "다시 점검" }).click();
  await expect(stat(page, "할당 가능한 메모리")).toContainText("확인 안 됨");
  await expect(stat(page, "할당 가능한 메모리")).not.toContainText("GiB");
  await expect(stat(page, "저장소 남은 양")).toContainText("확인 안 됨");
  await expect(row(page, "host-1")).toContainText("사용 확인 안 됨할당 확인 안 됨");
  await expect(row(page, "host-1")).not.toContainText("%");
  await shot(page, "hosts-unread");
  await row(page, "host-1").getByRole("link").click();
  await expect(page.getByText("가상 머신이 없습니다")).toHaveCount(0);
});

for (const [role, shown] of [["admin", 1], ["user", 0]] as const) {
  test(`the page of a VM ${shown ? "names" : "does not speak of"} its host to ${role}`, async ({ page }) => {
    const virtualMachine = { id: "web", projectId: "platform", name: "web", imageId: "i", status: "Running", cpu: 1, memoryBytes: GiB, rootDiskBytes: GiB, subnetId: "", createdAt: ago(9999) };
    await serve(page, { "/projects/platform/vms/web": { virtualMachine, runtimeStatus: "Running", nodeName: shown ? "host-1" : "", events: [] }, "/admin/hosts/host-1": { ...host("host-1"), virtualMachines: [] }, "/admin/hosts/host-1/usage": usageOf(0) }, role);
    await page.goto("/projects/platform/vms/web");
    await expect(page.getByRole("heading", { name: "네트워크" })).toBeVisible();
    await expect(page.getByText("호스트", { exact: true })).toHaveCount(shown);
    if (shown) {
      await page.getByRole("link", { name: "host-1" }).click();
      await expect(page).toHaveURL(/\/admin\/cluster\/hosts\/host-1$/);
    }
  });
}

test("a host shows what it used, and when it did not answer", async ({ page }) => {
  await serve(page, { "/admin/hosts/host-1": { ...host("host-1"), virtualMachines: [] }, "/admin/hosts/host-1/usage": usageOf(60) });
  await page.goto("/admin/cluster/hosts/host-1");
  const memory = page.locator(".card").filter({ has: page.getByRole("img", { name: /^메모리 그래프/ }) });
  await expect(memory).toContainText("31 GiB 중");
  await expect(memory.locator('[data-gap="off"]')).toHaveCount(1);
  await expect(memory.locator('[data-gap="unread"]')).toHaveCount(1);
  await expect(page.locator(".vm-usage-key").first()).toHaveText("응답 없음");
  await expect(page.getByRole("img", { name: /그래프/ })).toHaveCount(3);
  await page.getByText("표", { exact: true }).click();
  await expect(page.getByRole("cell", { name: "응답 없음" })).toHaveCount(10);
  await expect(page.getByRole("cell", { name: "45 GiB" }).first()).toBeVisible();
});
