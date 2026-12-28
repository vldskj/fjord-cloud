import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// The network part of the page that creates a VM, with the API answered here.
const network = (id: string) => ({ id, projectId: "platform", name: id, cidr: "10.1.0.0/16", status: "Ready", createdAt: "2026-12-26T00:00:00Z" });
const subnet = (id: string, networkId: string, status = "Ready") => ({
  id, projectId: "platform", networkId, name: id, cidr: "10.1.1.0/24", gateway: "10.1.1.1", type: "private", status, createdAt: "2026-12-26T00:00:00Z",
});

async function serve(page: Page, { networking = true, networks = ["one", "two", "empty"], refuse = { code: "SUBNET_REQUIRED", message: "subnetId is required" } as object } = {}) {
  const sent: Array<Record<string, unknown>> = [];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "").replace("/projects/platform", "");
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    if (route.request().method() === "POST" && path === "/vms") {
      sent.push(route.request().postDataJSON());
      return route.fulfill({ status: 400, json: { error: refuse } });
    }
    switch (path) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: networking } });
      case "/auth/me":
        return reply({ id: "minji", displayName: "Minji", role: "user", mustChangePassword: false });
      case "/projects":
        return reply([{ id: "platform", name: "Platform" }]);
      case "/images":
        return reply([
          { id: "cirros", name: "CirrOS", scope: "public", status: "Ready", osType: "linux", minRootDiskBytes: 1 },
          { id: "tiny", name: "Tiny", scope: "public", status: "Ready", osType: "linux", minRootDiskBytes: 1, noCloudInit: true },
          { id: "win", name: "Windows Server", scope: "public", status: "Ready", osType: "windows", minRootDiskBytes: 1 },
        ]);
      case "/machine-types":
        return reply([{ id: "small", name: "Small", cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 31 }]);
      case "/machine-types/custom":
        return reply({ enabled: false, maxCpu: 1, maxMemoryBytes: 1, maxRootDiskBytes: 1 });
      case "/networks":
        return reply(networks.map(network));
      case "/networks/one/subnets":
        return reply([subnet("one-broken", "one", "Failed"), subnet("one-going", "one", "Deleting"), subnet("one-a", "one"), subnet("one-b", "one")]);
      case "/networks/two/subnets":
        return reply([subnet("two-a", "two")]);
    }
    return reply([]);
  });
  await page.goto("/projects/platform/vms/new");
  await page.getByLabel("가상 머신 이름").fill("web");
  return sent;
}

const create = (page: Page) => page.getByRole("button", { name: "가상 머신 만들기" });

test("a VM starts on the first subnet that works, and needs one", async ({ page }) => {
  const sent = await serve(page);
  const vpc = page.getByLabel("VPC", { exact: true });
  await expect(vpc).toHaveValue("one");
  await expect(vpc.getByRole("option")).toHaveText(["one (10.1.0.0/16)", "two (10.1.0.0/16)", "empty (10.1.0.0/16)"]); // no "none"
  await expect(page.getByRole("radio", { name: /one-going/ })).toBeDisabled();
  await expect(page.getByRole("radio", { name: /one-a/ })).toBeChecked();
  await expect(page.locator(".create-summary")).toContainText("one / one-a");
  await expect(create(page)).toBeEnabled();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-create.png`, fullPage: true });
  }

  await vpc.selectOption("empty");
  await expect(page.getByText("이 VPC에 서브넷이 없습니다")).toBeVisible();
  await expect(create(page)).toBeDisabled();
  await vpc.selectOption("two");
  await expect(page.getByRole("radio", { name: /two-a/ })).toBeChecked();
  await create(page).click();
  await expect(page.getByRole("alert").filter({ hasText: "서브넷을 고르세요" })).toBeVisible();
  expect(sent.map((body) => body.subnetId)).toEqual(["two-a"]);
});

test("a project without a VPC is told to make one first", async ({ page }) => {
  await serve(page, { networks: [] });
  await expect(page.getByText("이 프로젝트에 아직 VPC가 없습니다")).toBeVisible();
  await expect(create(page)).toBeDisabled();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-create-none.png`, fullPage: true });
  }
  await page.getByRole("link", { name: "VPC 만들기" }).click();
  await expect(page).toHaveURL(/\/vpcs\/new$/);
});

test("without VPC networking a VM goes on the default network", async ({ page }) => {
  const sent = await serve(page, { networking: false });
  await expect(page.getByText("이 클러스터는 VPC 네트워크가 꺼져 있어 기본 파드 네트워크에 붙습니다.")).toBeVisible();
  await create(page).click();
  await expect.poll(() => sent.length).toBe(1);
  expect(sent[0].subnetId).toBeUndefined();
});

test("new volumes are mounted at first boot unless the image cannot", async ({ page }) => {
  const sent = await serve(page);
  await page.getByRole("button", { name: "볼륨 추가" }).click();
  const mount = page.getByRole("switch", { name: "포맷하고 /mnt/<볼륨 이름>에 마운트" });
  await expect(mount).toBeChecked();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-create-volumes.png`, fullPage: true });
  }
  await create(page).click();
  await page.locator(".choice").filter({ hasText: "Windows Server" }).click();
  await expect(mount).toBeDisabled();
  await expect(mount).not.toBeChecked();
  await expect(page.getByText("ISO 설치, Windows, CirrOS는 자동으로 마운트하지 못합니다.")).toBeVisible();
  await create(page).click();
  await page.locator(".choice").filter({ hasText: "CirrOS" }).click();
  await page.getByText("포맷하고 /mnt/<볼륨 이름>에 마운트").click();
  await expect(mount).not.toBeChecked();
  await create(page).click();
  await expect.poll(() => sent.length).toBe(3);
  expect(sent.map((body) => body.mountVolumes)).toEqual([true, undefined, undefined]);
  expect(sent.map((body) => (body.volumes as unknown[]).length)).toEqual([1, 1, 1]);
});

test("an SSH key that cannot be read is an error of its field", async ({ page }) => {
  const sent = await serve(page, { refuse: { code: "INVALID_SSH_KEY", message: "line 2 is not an SSH public key", line: 2 } });
  const key = page.getByLabel("SSH 공개 키 (선택)");
  await key.fill("# mine\nno-pty");
  await expect(page.locator(".field-error", { hasText: "2번째 줄을 SSH 공개 키로 읽을 수 없습니다" })).toBeVisible();
  await expect(create(page)).toBeDisabled();
  // The API has the last word: it knows more about keys than the screen.
  await key.fill("# mine\nssh-dss AAAAB3NzaC1kc3M= old");
  await create(page).click();
  const error = page.locator(".field-error", { hasText: "2번째 줄을 SSH 공개 키로 읽을 수 없습니다" });
  await expect(error).toBeInViewport();
  await expect(key).toBeFocused();
  await expect(page.getByRole("alert")).toHaveCount(0);
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-create-ssh.png` });
  }
  await key.press("End");
  await key.press("x");
  await expect(error).toHaveCount(0);
  await create(page).click();
  await expect(error).toBeVisible();
  expect(sent).toHaveLength(2);
});

test("the form says whom a password makes, and that some images take no user", async ({ page }) => {
  const sent = await serve(page);
  await expect(page.getByText("비워 두면 계정을 새로 만들지 않습니다")).toBeVisible();
  await page.getByLabel("비밀번호").fill("pw");
  await expect(page.getByText("비워 두면 cloudia 계정을 만듭니다")).toBeVisible();
  await page.getByLabel("사용자 이름").fill("me");
  await page.locator(".choice").filter({ hasText: "Tiny" }).click();
  await expect(page.getByText("cirros / gocubsgo로 로그인하세요")).toBeVisible();
  await expect(page.getByLabel("사용자 이름")).toBeDisabled();
  await expect(page.getByLabel("사용자 이름")).toHaveValue("");
  await expect(page.getByLabel("비밀번호")).toBeDisabled();
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/vm-create-no-accounts.png`, fullPage: true });
  }
  await create(page).click();
  await expect.poll(() => sent.length).toBe(1);
  expect(sent[0].cloudInit).toEqual({});
});
