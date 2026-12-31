import { expect, test, type Page } from "@playwright/test";

import { shot } from "./shot";

// What the API refuses while something else goes on with the same VM or volume is off on its pages, with the reason.

const createdAt = "2026-12-27T00:00:00Z";
const GIB = 2 ** 30;

type Row = Record<string, unknown>;
type Mock = { growth?: boolean; vm?: Row; detail?: Row; volume?: Row; snapshots?: Row[]; backups?: Row[] };

async function open(page: Page, path: string, m: Mock) {
  const vm = {
    id: "x", projectId: "p", name: "web", createdAt, status: "Stopped", cpu: 1, memoryBytes: GIB, rootDiskBytes: 20 * GIB, imageId: "i", subnetId: "",
    osType: "linux", firmware: "bios", ...m.vm,
  };
  const volume = { id: "d", projectId: "p", name: "data-1", status: "Available", sizeBytes: 20 * GIB, createdAt, ...m.volume };
  const media = { drive: true, imageId: "iso", status: "Inserted" };
  const all: Record<string, unknown> = {
    "/auth/me": { id: "me", displayName: "나", role: "user", mustChangePassword: false },
    "/projects": [{ id: "p", name: "P", description: "", createdAt }],
    "/projects/p/vms": [vm],
    // Made for each request, as a test may change m.detail on the way.
    get "/projects/p/vms/x"() {
      return { virtualMachine: vm, runtimeStatus: vm.status, events: [], securityGroups: [], dataVolumePhase: "Succeeded", pvcCapacity: "20Gi", media, ...m.detail };
    },
    "/projects/p/volumes": [volume],
    "/projects/p/volumes/d": volume,
    "/projects/p/snapshots": m.snapshots ?? [],
    "/projects/p/snapshots/ready": (m.snapshots ?? []).find((s) => s.id === "ready"),
  };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const at = new URL(route.request().url()).pathname.replace("/api/v1", "");
    if (at === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, volumeGrowth: m.growth ?? true, vmMoves: true, backups: Boolean(m.backups) } });
    }
    if (at === "/projects/p/backups") {
      return route.fulfill({ json: { data: m.backups ?? [], store: { known: true } } });
    }
    return route.fulfill({ json: { data: all[at] ?? [] } });
  });
  await page.goto(`/projects/p/${path}`);
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
}

const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true });

async function off(page: Page, names: string[], reason: string) {
  for (const name of names) {
    await expect(button(page, name), name).toBeDisabled();
    await expect(button(page, name), name).toHaveAttribute("title", reason);
  }
}

async function on(page: Page, names: string[]) {
  for (const name of names) {
    await expect(button(page, name), name).toBeEnabled();
  }
}

const snapshot = (id: string, status: string, extra: Row = {}) => ({
  id, projectId: "p", name: id, source: "rootdisk", volumeId: "", volumeName: "", vmId: "x", vmName: "web", sizeBytes: 20 * GIB, status, createdAt,
  holdsDisk: status !== "Ready", ...extra,
});
const ofVolume = { source: "volume", volumeId: "d", volumeName: "data-1", vmId: undefined };
const attached = { status: "InUse", vmId: "x" };

test("with nothing else going on, a stopped VM and its disks can be changed", async ({ page }) => {
  await open(page, "vms/x", { volume: attached, snapshots: [snapshot("ready", "Ready")], backups: [] });
  await on(page, ["시작", "삭제", "이미지로 만들기", "백업 만들기"]);
  await page.getByRole("tab", { name: "볼륨" }).click();
  await on(page, ["볼륨 추가", "떼기", "바꾸기", "빼기", "크기 늘리기"]);
  await page.getByRole("tab", { name: "스냅샷" }).click();
  await on(page, ["스냅샷 뜨기", "스냅샷으로 되돌리기"]);
});

test("a VM that a move turns off and on keeps its disks and snapshots as they are", async ({ page }) => {
  const reason = "관리자가 가상 머신을 옮기는 중입니다";
  await open(page, "vms/x", { volume: attached, snapshots: [snapshot("ready", "Ready")], detail: { moving: true }, backups: [] });
  await off(page, ["시작", "다시 시작", "이미지로 만들기", "백업 만들기"], reason);
  await on(page, ["삭제"]);
  await page.getByRole("tab", { name: "볼륨" }).click();
  await off(page, ["볼륨 추가", "떼기", "바꾸기", "빼기"], reason);
  await page.getByRole("tab", { name: "스냅샷" }).click();
  await off(page, ["스냅샷 뜨기", "스냅샷으로 되돌리기"], reason);
});

test("a VM that is moved while it runs keeps only its disks and its ISO, until the move is done", async ({ page }) => {
  const reason = "관리자가 가상 머신을 옮기는 중입니다";
  const told = page.getByText("관리자가 가상 머신을 켜 둔 채 다른 호스트로 옮기는 중입니다");
  const detail: Row = { movingRunning: true };
  await open(page, "vms/x", { vm: { status: "Running" }, volume: attached, detail, backups: [] });
  await expect(told).toBeVisible();
  await on(page, ["중지", "다시 시작", "삭제"]);
  await page.getByRole("tab", { name: "볼륨" }).click();
  await off(page, ["볼륨 추가", "떼기", "바꾸기", "빼기"], reason);
  await expect(button(page, "크기 늘리기")).toBeDisabled();
  delete detail.movingRunning;
  // Sooner than the page is read when nothing goes on.
  await expect(told).toHaveCount(0, { timeout: 7000 });
  await on(page, ["볼륨 추가", "떼기"]);
});

for (const status of ["Running", "Stopped"]) {
  test(`a volume stays as it is while its VM, ${status} now, is moved`, async ({ page }) => {
    const reason = "관리자가 가상 머신을 옮기는 중입니다";
    const volume: Row = { id: "d", projectId: "p", name: "data-1", sizeBytes: 20 * GIB, createdAt, ...attached, vmMoving: true };
    await open(page, "volumes/d", { vm: { status }, backups: [] });
    await page.route("**/api/v1/projects/p/volumes/d", (route) => route.fulfill({ json: { data: volume } }));
    await page.reload();
    await off(page, ["떼기", "크기 늘리기", "스냅샷 뜨기"], reason);
    await expect(page.getByText(`스냅샷 뜨기 · 크기 늘리기 · 떼기: ${reason}`)).toBeVisible();
    await shot(page, `volume-vm-moving-${status}`);
    delete volume.vmMoving;
    // Sooner than the page is read when nothing goes on.
    await expect(button(page, "떼기")).toBeEnabled({ timeout: 7000 });
    await on(page, ["크기 늘리기"]);
  });
}

test("a VM being deleted keeps its volumes and its ISO", async ({ page }) => {
  await open(page, "vms/x/volumes", { volume: attached, vm: { status: "Deleting" } });
  await off(page, ["볼륨 추가", "떼기", "바꾸기", "빼기"], "가상 머신을 삭제하는 중입니다");
  await page.goto("/projects/p/volumes/d");
  await off(page, ["떼기"], "가상 머신을 삭제하는 중입니다");
});

for (const [status, reason] of [["Creating", "스냅샷을 뜨는 중입니다"], ["Failed", "실패한 스냅샷을 먼저 지우세요"]]) {
  test(`a VM whose root disk has a snapshot that is ${status} neither starts nor goes`, async ({ page }) => {
    const snapshots = [snapshot("ready", "Ready"), snapshot("other", status)];
    await open(page, "vms/x", { snapshots, backups: [] });
    await off(page, ["시작", "삭제", "백업 만들기"], reason);
    await expect(page.getByText(`시작 · 삭제: ${reason}`)).toBeVisible();
    await page.getByRole("tab", { name: "스냅샷" }).click();
    await off(page, ["스냅샷으로 되돌리기"], reason);
    await on(page, ["스냅샷 뜨기"]);
    await page.goto("/projects/p/snapshots/ready");
    await expect(page.getByText(new RegExp(`되돌리기: ${reason}`))).toBeVisible();
  });

  test(`a volume that has a snapshot that is ${status} is not attached, reverted, backed up or deleted`, async ({ page }) => {
    await open(page, "volumes/d", { snapshots: [snapshot("ready", "Ready", ofVolume), snapshot("other", status, ofVolume)], backups: [] });
    await off(page, ["가상 머신에 붙이기", "스냅샷으로 되돌리기", "백업 만들기", "삭제"], reason);
    await on(page, ["스냅샷 뜨기", "크기 늘리기"]);
    await expect(page.getByText(`스냅샷으로 되돌리기 · 가상 머신에 붙이기 · 삭제: ${reason}`)).toBeVisible();
  });
}

test("a VM does not start while a snapshot of its volume is taken, and can be deleted without the volume", async ({ page }) => {
  await open(page, "vms/x", { volume: attached, snapshots: [snapshot("other", "Creating", ofVolume)] });
  await off(page, ["시작"], "스냅샷을 뜨는 중입니다");
  await on(page, ["삭제"]);
});

const backup = (kind: string, sourceId: string) => ({ id: "b", projectId: "p", name: "nightly", kind, sourceId, status: "Queued", createdAt });

test("a VM whose backup waits keeps its disks as they are, but not its ISO", async ({ page }) => {
  const reason = "백업 nightly 진행 중입니다";
  await open(page, "vms/x", { volume: attached, snapshots: [snapshot("ready", "Ready")], backups: [backup("vm", "x")] });
  await off(page, ["삭제", "이미지로 만들기"], reason);
  await expect(page.getByText(`삭제: ${reason}`)).toBeVisible();
  await page.getByRole("tab", { name: "볼륨" }).click();
  await off(page, ["볼륨 추가", "떼기"], reason);
  await on(page, ["바꾸기", "빼기"]);
  await page.getByRole("tab", { name: "스냅샷" }).click();
  await off(page, ["스냅샷 뜨기", "스냅샷으로 되돌리기"], reason);
  await page.goto("/projects/p/volumes/d");
  await off(page, ["스냅샷 뜨기", "떼기"], reason);
  await page.goto("/projects/p/snapshots/ready");
  await expect(page.getByText(new RegExp(`되돌리기: ${reason}`))).toBeVisible();
});

test("a volume whose backup waits is not attached, snapshotted, reverted, backed up again or deleted", async ({ page }) => {
  const reason = "백업 nightly 진행 중입니다";
  await open(page, "volumes/d", { snapshots: [snapshot("ready", "Ready", ofVolume)], backups: [backup("volume", "d")] });
  await off(page, ["스냅샷 뜨기", "스냅샷으로 되돌리기", "가상 머신에 붙이기", "백업 만들기", "삭제"], reason);
  await expect(page.getByText(`스냅샷 뜨기 · 스냅샷으로 되돌리기 · 가상 머신에 붙이기 · 삭제: ${reason}`)).toBeVisible();
});

test("a VM held after it was made from a backup can be deleted, and nothing else is done to its disks", async ({ page }) => {
  const reason = "가상 머신을 백업으로 만드는 중이거나 확인이 필요합니다";
  await open(page, "vms/x", { vm: { restoreState: "Held" }, volume: attached, snapshots: [snapshot("ready", "Ready")], backups: [] });
  await on(page, ["삭제"]);
  await page.getByRole("tab", { name: "볼륨" }).click();
  await off(page, ["볼륨 추가", "떼기"], reason);
  await page.getByRole("tab", { name: "스냅샷" }).click();
  await off(page, ["스냅샷 뜨기", "스냅샷으로 되돌리기"], reason);
});

test("a snapshot that was ready once holds nothing, however it reads later", async ({ page }) => {
  const read = [{}, ofVolume].flatMap((of, i) => [
    snapshot(`ready${i}`, "Ready", of),
    snapshot(`lost${i}`, "Failed", { ...of, holdsDisk: false }),
    snapshot(`late${i}`, "Creating", { ...of, holdsDisk: false }),
  ]);
  await open(page, "vms/x", { snapshots: read, backups: [] });
  await on(page, ["시작", "삭제", "백업 만들기"]);
  await page.goto("/projects/p/volumes/d");
  await on(page, ["가상 머신에 붙이기", "백업 만들기", "삭제"]);
});

for (const [name, growth, growMessage, blocked] of [
  ["still grows", true, undefined, true],
  ["stopped growing with an error", true, "no space left", false],
  ["does not grow on this storage", false, undefined, false],
] as const) {
  test(`a disk that ${name} is ${blocked ? "not " : ""}backed up`, async ({ page }) => {
    const check = () => (blocked ? off(page, ["백업 만들기"], "늘리는 중입니다") : on(page, ["백업 만들기"]));
    await open(page, "volumes/d", { growth, volume: { growing: true, growMessage }, backups: [] });
    await check();
    await page.unrouteAll();
    await open(page, "vms/x", { growth, volume: { ...attached, growing: true, growMessage }, backups: [] });
    await check();
    await page.unrouteAll();
    await open(page, "vms/x", { growth, detail: { rootDiskGrowing: true, rootDiskGrowMessage: growMessage }, backups: [] });
    await check();
  });
}

for (const [reason, text] of [
  ["BACKUP_IN_PROGRESS", "볼륨은 만들었지만 가상 머신에 붙이지 못했습니다: 백업이 기다리거나 진행 중입니다. 끝나거나 취소한 뒤에 하세요. 볼륨은 볼륨 목록에 있습니다"],
  ["VOLUME_ATTACH_FAILED", "볼륨은 만들었지만 가상 머신에 붙이지 못했습니다: 클러스터에서 오류가 났습니다. 볼륨은 볼륨 목록에 있습니다"],
  ["SOMETHING_NEW", "볼륨은 만들었지만 가상 머신에 붙이지 못했습니다. 볼륨은 볼륨 목록에 있습니다"],
  [undefined, "볼륨은 만들었지만 가상 머신에 붙이지 못했습니다. 볼륨은 볼륨 목록에 있습니다"],
] as const) {
  test(`a new volume that was not attached says why: ${reason ?? "not told"}`, async ({ page }) => {
    await open(page, "vms/x/volumes", { backups: [] });
    await page.route(/\/projects\/p\/volumes(\?|$)/, (route) =>
      route.request().method() === "POST"
        ? route.fulfill({ status: 409, json: { error: { code: "VOLUME_CREATED_NOT_ATTACHED", message: "volume data-2 was created: node-7", reason } } })
        : route.fallback(),
    );
    await button(page, "볼륨 추가").click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("textbox", { name: "이름" }).fill("data-2");
    await dialog.getByRole("button", { name: "만들고 붙이기" }).click();
    await expect(dialog.getByText(text, { exact: true })).toBeVisible();
    await expect(dialog.getByText("node-7")).toHaveCount(0);
  });
}
