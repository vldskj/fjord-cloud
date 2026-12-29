import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { execFileSync } from "node:child_process";
import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { escapeWith, slowRendering } from "./escape";
import { shot } from "./shot";

// Key pairs, with the API answered here. ssh-keygen checks the keys the browser makes.
const saved = (name: string, id = `key-${name}`) => ({
  id, name, type: "ED25519", fingerprint: `SHA256:${name}${"x".repeat(43)}`.slice(0, 50), publicKey: `ssh-ed25519 AAAA${name} ${name}`, createdAt: "2026-12-28T00:00:00Z",
});
type Pair = ReturnType<typeof saved>;

async function serve(page: Page, { pairs = [] as Pair[], keyPairs = true, answers = [] as Array<{ status: number; error: object } | "lost"> } = {}) {
  const sent: Array<{ method: string; path: string; body: string }> = [];
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace("/api/v1", "").replace("/projects/platform", "");
    const reply = (data: unknown, status = 200) => route.fulfill({ status, json: { data } });
    if (request.method() !== "GET") {
      sent.push({ method: request.method(), path, body: request.postData() ?? "" });
    }
    if (request.method() === "POST" && path === "/key-pairs") {
      const { name, publicKey } = request.postDataJSON() as { name: string; publicKey: string };
      const answer = answers.shift();
      if (answer === "lost") {
        pairs.unshift({ ...saved(name), publicKey: `${publicKey} ${name}` });
        return route.abort();
      }
      if (answer) {
        return route.fulfill({ status: answer.status, json: { error: answer.error } });
      }
      const pair = { ...saved(name), publicKey: `${publicKey} ${name}` };
      pairs = [pair, ...pairs.filter((other) => other.name !== name)];
      return reply(pair, 201);
    }
    if (request.method() === "DELETE") {
      pairs = pairs.filter((pair) => path !== `/key-pairs/${pair.id}`);
      return route.fulfill({ status: 204 });
    }
    if (request.method() === "POST" && path === "/vms") {
      return route.fulfill({ status: 400, json: { error: { code: "SUBNET_REQUIRED", message: "" } } });
    }
    switch (path) {
      case "/health":
        return route.fulfill({ json: { status: "ok", vpcNetworking: false, keyPairs } });
      case "/auth/me":
        return reply({ id: "minji", displayName: "Minji", role: "user", mustChangePassword: false });
      case "/projects":
        return reply([{ id: "platform", name: "Platform" }]);
      case "/key-pairs":
        return reply(pairs);
      case "/images":
        return reply([
          { id: "cirros", name: "CirrOS", scope: "public", status: "Ready", osType: "linux", minRootDiskBytes: 1 },
          { id: "win", name: "Windows Server", scope: "public", status: "Ready", osType: "windows", minRootDiskBytes: 1 },
        ]);
      case "/machine-types":
        return reply([{ id: "small", name: "Small", cpu: 1, memoryBytes: 2 ** 30, rootDiskBytes: 2 ** 31 }]);
      case "/machine-types/custom":
        return reply({ enabled: false, maxCpu: 1, maxMemoryBytes: 1, maxRootDiskBytes: 1 });
    }
    return reply([]);
  });
  return sent;
}

// realKey is a key pair of ssh-keygen: its public half and the lines of its private file.
function realKey(...options: string[]) {
  const file = join(mkdtempSync(join(tmpdir(), "fjord-key-")), "key");
  execFileSync("ssh-keygen", ["-q", "-N", "", "-C", "minji@laptop", "-f", file, ...(options.length ? options : ["-t", "ed25519"])]);
  const body = readFileSync(file, "utf8").trim().split("\n").slice(1, -1).join("\n");
  return { publicKey: readFileSync(`${file}.pub`, "utf8").trim(), body };
}

// What people paste that is not a public key. All of it must stay in the browser.
function notPublic() {
  const { publicKey, body } = realKey();
  return [
    `-----BEGIN OPENSSH PRIVATE KEY-----\n${body}\n-----END OPENSSH PRIVATE KEY-----`,
    body,
    body.replace(/\n/g, ""),
    `${publicKey}\n${body}`,
    `${publicKey} ${body.replace(/\n/g, "")}`,
    `PuTTY-User-Key-File-3: ssh-ed25519\nEncryption: none\nComment: a\nPublic-Lines: 1\n${publicKey.split(" ")[1]}\nPrivate-Lines: 1\nAAAAIHNlY3JldA==\nPrivate-MAC: 00`,
    publicKey.split(" ")[1],
    publicKey.slice(0, 60),
    "hello",
  ];
}

const dialog = (page: Page) => page.getByRole("dialog");
const button = (page: Page, name: string) => dialog(page).getByRole("button", { name, exact: true });

async function startNew(page: Page, name: string) {
  await page.goto("/projects/platform/key-pairs");
  await page.getByRole("button", { name: "키 페어 만들기" }).click();
  await dialog(page).getByLabel("이름").fill(name);
}

test("a new key is made in the browser and its private half leaves it only as the file", async ({ page }) => {
  const sent = await serve(page);
  const logged: string[] = [];
  page.on("console", (message) => logged.push(message.text()));
  await startNew(page, "macbook");
  await shot(page, "key-new");
  await button(page, "만들기").click();
  await expect(dialog(page)).toContainText("이 창을 닫으면 개인 키를 다시 받을 수 없습니다.");
  await expect(dialog(page)).toContainText("ssh -i macbook.pem");
  await shot(page, "key-save");
  const downloading = page.waitForEvent("download");
  await button(page, "개인 키 저장 (macbook.pem)").click();
  const download = await downloading;
  expect(download.suggestedFilename()).toBe("macbook.pem");
  const file = join(mkdtempSync(join(tmpdir(), "fjord-key-")), "macbook.pem");
  await download.saveAs(file);
  chmodSync(file, 0o600);

  // It is the private half of what was sent, and ssh can use it.
  expect(sent.map(({ method, path }) => `${method} ${path}`)).toEqual(["POST /key-pairs"]);
  const body = JSON.parse(sent[0].body) as Record<string, string>;
  expect(Object.keys(body).sort()).toEqual(["name", "publicKey"]);
  const read = execFileSync("ssh-keygen", ["-y", "-f", file]).toString().trim();
  expect(read).toBe(`${body.publicKey} macbook`);
  writeFileSync(`${file}.text`, "hello");
  execFileSync("ssh-keygen", ["-Y", "sign", "-f", file, "-n", "test", `${file}.text`], { stdio: "pipe" });

  // Nor is it kept anywhere in the page.
  const lines = readFileSync(file, "utf8").split("\n").filter((line) => line && !line.startsWith("-----"));
  await button(page, "닫기").click();
  await expect(dialog(page)).toHaveCount(0);
  const kept = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, history.state, location.href, document.documentElement.outerHTML]));
  for (const line of lines.slice(1)) {
    expect(kept + logged.join("\n") + sent[0].body).not.toContain(line);
  }
  await expect(page.getByRole("heading", { name: "내 키 페어" })).toBeVisible();
  await expect(page.getByRole("button", { name: "macbook" })).toBeVisible();
});

test("keys of every length of name are ones ssh reads", async ({ page }) => {
  await serve(page);
  const dir = mkdtempSync(join(tmpdir(), "fjord-key-"));
  for (const name of ["a", "ab", "abc", "abcd", "abcde", "abcdef", "abcdefg", "a".repeat(63)]) {
    await startNew(page, name);
    await button(page, "만들기").click();
    const downloading = page.waitForEvent("download");
    await button(page, `개인 키 저장 (${name}.pem)`).click();
    const file = join(dir, `${name}.pem`);
    await (await downloading).saveAs(file);
    chmodSync(file, 0o600);
    expect(execFileSync("ssh-keygen", ["-y", "-f", file]).toString()).toContain(` ${name}`);
  }
});

test("Esc as the private key comes does not lose it", async ({ page }) => {
  await slowRendering(page);
  await serve(page);
  await startNew(page, "macbook");
  const escaped = await escapeWith(page, "[role=dialog] .alert-warning");
  await button(page, "만들기").click();
  await expect.poll(escaped).toBe(true);
  await page.waitForTimeout(300); // time for it to go
  await expect(dialog(page)).toHaveCount(1); // the key, or the question whether to close without saving it
  if (await button(page, "돌아가기").isVisible()) {
    await button(page, "돌아가기").click();
  }
  await expect(button(page, "개인 키 저장 (macbook.pem)")).toBeVisible();
});

test("closing without saving asks first", async ({ page }) => {
  await serve(page);
  await startNew(page, "macbook");
  await button(page, "만들기").click();
  await button(page, "닫기").click();
  await expect(dialog(page)).toContainText("닫으면 이 키 페어로는 접속할 수 없습니다.");
  await shot(page, "key-unsaved");
  await button(page, "돌아가기").click();
  await expect(button(page, "개인 키 저장 (macbook.pem)")).toBeVisible();
  await page.keyboard.press("Escape");
  await button(page, "저장하지 않고 닫기").click();
  await expect(dialog(page)).toHaveCount(0);
});

test("the same key is sent again when the answer got lost", async ({ page }) => {
  const sent = await serve(page, { answers: ["lost"] });
  await startNew(page, "macbook");
  await button(page, "만들기").click();
  await expect(dialog(page).getByRole("alert")).toBeVisible();
  await expect(button(page, "개인 키 저장 (macbook.pem)")).toHaveCount(0);
  await button(page, "만들기").click();
  await expect(button(page, "개인 키 저장 (macbook.pem)")).toBeVisible();
  expect(sent).toHaveLength(2);
  expect(sent[1].body).toBe(sent[0].body);
});

test("a public key is registered, and a private one is not sent", async ({ page }) => {
  const sent = await serve(page, { answers: [{ status: 409, error: { code: "KEY_PAIR_EXISTS", message: "", name: "old" } }] });
  await page.goto("/projects/platform/key-pairs");
  await expect(page.getByText("키 페어가 없습니다")).toBeVisible();
  await page.getByRole("button", { name: "키 페어 만들기" }).click();
  await dialog(page).getByText("공개 키 등록").click();
  await dialog(page).getByLabel("이름").fill("office");
  const field = dialog(page).getByLabel("공개 키", { exact: true });
  await field.fill("-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0");
  await expect(dialog(page)).toContainText("개인 키입니다. .pub 파일의 내용을 넣으세요");
  await shot(page, "key-private-pasted");
  await expect(button(page, "등록")).toBeDisabled();
  await dialog(page).getByLabel("이름").press("Enter");
  expect(sent).toEqual([]);

  for (const typed of notPublic()) {
    await field.fill(typed);
    await expect(button(page, "등록")).toBeDisabled();
    await dialog(page).getByLabel("이름").press("Enter");
  }
  expect(sent).toEqual([]);

  const { publicKey } = realKey("-t", "rsa", "-b", "2048");
  await field.fill(publicKey);
  await button(page, "등록").click();
  await expect(dialog(page).getByRole("alert")).toHaveText("같은 키가 이미 있습니다: old");
  await button(page, "등록").click();
  await expect(dialog(page)).toHaveCount(0);
  expect(JSON.parse(sent[1].body)).toEqual({ name: "office", publicKey });
  await expect(page.getByRole("button", { name: "office" })).toBeVisible();

  await page.getByRole("button", { name: "키 페어 만들기" }).click();
  await dialog(page).getByLabel("이름").fill("a b");
  await expect(dialog(page)).toContainText("이름은 영문이나 숫자로 시작하고");
  await expect(button(page, "만들기")).toBeDisabled();
});

test("the list finds, shows and deletes", async ({ page }) => {
  const sent = await serve(page, { pairs: [saved("macbook"), saved("office")] });
  await page.goto("/projects/platform/key-pairs");
  await expect(page.locator("tbody tr")).toHaveCount(2);
  await page.getByLabel("이름 또는 지문으로 찾기").fill("SHA256:off");
  await expect(page.locator("tbody tr")).toHaveCount(1);
  await page.getByRole("button", { name: "office" }).click();
  await expect(dialog(page)).toContainText("ssh-ed25519 AAAAoffice office");
  await button(page, "닫기").click();
  await page.locator("tbody").getByRole("checkbox").check();
  await shot(page, "key-list");
  await page.getByRole("button", { name: "삭제" }).click();
  await expect(dialog(page)).toContainText("이미 만든 가상 머신에는 이 키로 계속 접속할 수 있습니다.");
  await shot(page, "key-delete");
  await dialog(page).getByRole("button", { name: /삭제/ }).click();
  await expect(dialog(page)).toHaveCount(0);
  await page.getByLabel("이름 또는 지문으로 찾기").fill("");
  await expect(page.locator("tbody tr")).toHaveCount(1);
  expect(sent.map(({ method, path }) => `${method} ${path}`)).toEqual(["DELETE /key-pairs/key-office"]);
});

test("the menu has a link only when the API keeps key pairs", async ({ page }) => {
  await serve(page, { keyPairs: false });
  await page.goto("/projects/platform/vms/new");
  await expect(page.getByLabel("SSH 공개 키 (선택)")).toBeVisible();
  await expect(page.getByRole("link", { name: "키 페어" })).toHaveCount(0);
  await expect(page.locator(".nav-item-planned").filter({ hasText: "키 페어" })).toBeVisible();
  await serve(page);
  await page.goto("/projects/platform/vms");
  await page.getByRole("link", { name: "키 페어" }).click();
  await expect(page).toHaveURL(/\/key-pairs$/);
});

test("a VM gets a saved key, a typed one or none", async ({ page }) => {
  const sent = await serve(page, { pairs: [saved("macbook"), saved("office")] });
  await page.goto("/projects/platform/vms/new");
  await page.getByLabel("가상 머신 이름").fill("web");
  const submit = page.getByRole("button", { name: "가상 머신 만들기" });
  const cloudInit = async () => {
    const count = sent.length;
    await submit.click();
    await expect.poll(() => sent.length).toBe(count + 1);
    return (JSON.parse(sent[count].body) as { cloudInit: object }).cloudInit;
  };
  await expect(page.getByRole("radio", { name: "저장된 키" })).toBeChecked();
  await expect(page.locator(".create-summary")).toContainText("macbook");
  await shot(page, "key-vm");
  expect(await cloudInit()).toEqual({ keyPairId: "key-macbook" });
  await page.getByLabel("키 페어", { exact: true }).selectOption("key-office");
  expect(await cloudInit()).toEqual({ keyPairId: "key-office" });

  await page.getByText("직접 붙여 넣기").click();
  const typed = page.getByLabel("SSH 공개 키 (선택)");
  for (const bad of notPublic()) {
    await typed.fill(bad);
    await expect(submit).toBeDisabled();
  }
  // All that the API takes: options, comments, several keys, every type, and one key that a terminal wrapped.
  const [first, rsa, ecdsa] = [realKey(), realKey("-t", "rsa", "-b", "3072"), realKey("-t", "ecdsa", "-b", "384")].map((key) => key.publicKey);
  for (const good of [
    first,
    `# mine\n\nfrom="10.0.0.0/8",command="echo hi" ${first}\n${rsa}\n${ecdsa}`,
    first.split(" ").slice(0, 2).join(" "),
    (rsa.match(/.{1,80}/g) ?? []).join("\n"),
  ]) {
    await typed.fill(good);
    expect(await cloudInit()).toEqual({ sshPublicKey: good });
  }

  await page.locator(".choice").filter({ hasText: "Windows Server" }).click();
  await expect(page.getByText("Windows 이미지에는 SSH 키를 넣을 수 없습니다")).toBeVisible();
  await expect(page.getByRole("radio", { name: "저장된 키" })).toBeDisabled();
  await shot(page, "key-vm-windows");
  expect(await cloudInit()).toEqual({});
});

test("a key made while creating a VM is picked, and the form stays", async ({ page }) => {
  const sent = await serve(page);
  await page.goto("/projects/platform/vms/new");
  await page.getByLabel("가상 머신 이름").fill("web");
  await expect(page.getByRole("radio", { name: "없음" })).toBeChecked();
  await page.getByText("저장된 키").click();
  await expect(page.getByRole("button", { name: "가상 머신 만들기" })).toBeDisabled();
  await page.getByRole("button", { name: "키 페어 만들기" }).click();
  await dialog(page).getByLabel("이름").fill("fresh");
  await dialog(page).getByLabel("이름").press("Enter");
  const downloading = page.waitForEvent("download");
  await button(page, "개인 키 저장 (fresh.pem)").click();
  await downloading;
  await button(page, "닫기").click();
  await expect(page.getByLabel("가상 머신 이름")).toHaveValue("web");
  await expect(page.getByLabel("키 페어", { exact: true })).toHaveValue("key-fresh");
  await page.getByRole("button", { name: "가상 머신 만들기" }).click();
  await expect.poll(() => sent.length).toBe(2);
  expect(JSON.parse(sent[1].body)).toMatchObject({ name: "web", cloudInit: { keyPairId: "key-fresh" } });
});

test("a VM does not lose its key because the key pairs did not load", async ({ page }) => {
  const sent = await serve(page, { pairs: [saved("macbook")] });
  let answer: "none" | "error" = "none";
  let release = () => {};
  await page.route("**/api/v1/key-pairs", async (route) => {
    if (answer === "none") {
      await new Promise<void>((resolve) => (release = resolve));
    }
    return route.fulfill({ status: 500, json: { error: { code: "KEY_PAIRS_UNAVAILABLE", message: "" } } });
  });
  await page.goto("/projects/platform/vms/new");
  await page.getByLabel("가상 머신 이름").fill("web");
  const submit = page.getByRole("button", { name: "가상 머신 만들기" });
  await expect(page.getByRole("radio", { name: "없음" })).toBeEnabled();
  await expect(page.getByRole("radiogroup", { name: "SSH 키" }).getByRole("radio", { checked: true })).toHaveCount(0);
  await expect(submit).toBeDisabled();
  answer = "error";
  release();
  await expect(page.getByText("키 페어를 불러오지 못했습니다. SSH 키를 어떻게 넣을지 고르세요")).toBeVisible();
  await shot(page, "key-vm-not-loaded");
  await expect(submit).toBeDisabled();
  await page.getByRole("radiogroup", { name: "SSH 키" }).getByText("없음").click();
  await submit.click();
  await expect.poll(() => sent.length).toBe(1);
});

// Browsers leave crypto.subtle out of pages without HTTPS, and localhost counts as with it.
test("a key can be made without HTTPS", async ({ browser, baseURL }) => {
  const own = await browser.browserType().launch({ proxy: { server: baseURL! } }); // nginx answers under any name
  try {
    const page = await own.newPage({ baseURL: "http://192.0.2.1", locale: "ko-KR" });
    await serve(page);
    await startNew(page, "plain");
    expect(await page.evaluate(() => [isSecureContext, typeof crypto.subtle])).toEqual([false, "undefined"]);
    await button(page, "만들기").click();
    await expect(button(page, "개인 키 저장 (plain.pem)")).toBeVisible();
  } finally {
    await own.close();
  }
});
