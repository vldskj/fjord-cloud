import { readFile } from "node:fs/promises";
import { expect, test } from "@playwright/test";

// Makes a Kubernetes cluster on a real cluster through the console, adds a worker, upgrades and deletes it, all in a
// project of its own. It is skipped where there are none. backend/e2e looks at what runs in one.
const stamp = Date.now() % 100000;
const project = `uik8s${stamp}`;
const api = `/api/v1/projects/${project}`;
const networkId = `${project}-net`;
let machineType = "";
let made = false;

test.skip(!process.env.FJORD_UI_URL, "needs a deployed console");

test.afterAll(async ({ request }) => {
  if (!made) {
    return; // skipped, or failed before there was anything
  }
  test.setTimeout(12 * 60 * 1000);
  const list = async () => (await (await request.get(`${api}/kubernetes-clusters`)).json()).data ?? [];
  for (const { id } of await list()) {
    await request.delete(`${api}/kubernetes-clusters/${id}`);
  }
  await expect.poll(async () => (await list()).length, { timeout: 10 * 60 * 1000, intervals: [5000] }).toBe(0);
  await request.delete(`${api}/networks/${networkId}/subnets/${networkId}-a`);
  await request.delete(`${api}/networks/${networkId}`);
  if (machineType) {
    await request.delete(`/api/v1/admin/machine-types/${machineType}`);
  }
  expect((await request.delete(`/api/v1/admin/projects/${project}`)).status()).toBeLessThan(300);
});

test("make a cluster, add a worker, upgrade and delete it", async ({ page, request }) => {
  test.setTimeout(45 * 60 * 1000);
  const health = await (await request.get("/api/v1/health")).json();
  test.skip(!health.kubernetes || health.kubernetesVersions.length < 2, "the cluster runs no Kubernetes with two versions");
  const [next, first] = health.kubernetesVersions as string[];
  const shot = (name: string) => (process.env.SHOTS ? page.screenshot({ path: `${process.env.SHOTS}/real-k8s-${name}.png`, fullPage: true }) : undefined);
  const took = (what: string, since: number) => console.log(`${new Date().toTimeString().slice(0, 8)} ${what}: ${Math.round((Date.now() - since) / 1000)} s`);
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  expect((await request.post("/api/v1/admin/projects", { data: { id: project, name: project, description: "" } })).status()).toBe(201);
  made = true;
  const size = await request.post("/api/v1/admin/machine-types", { data: { name: project, cpu: 2, memoryBytes: 2 * 1024 ** 3, rootDiskBytes: 20 * 1024 ** 3 } });
  expect(size.status()).toBe(201);
  machineType = (await size.json()).data.id;
  const network = await request.post(`${api}/networks`, {
    data: { name: "net", cidr: "10.196.0.0/16", subnets: [{ name: "a", cidr: "10.196.1.0/24", type: "public" }] },
  });
  expect(network.status()).toBe(201);

  await page.goto(`/projects/${project}`);
  await page.getByRole("navigation", { name: "주 메뉴" }).getByRole("link", { name: "클러스터" }).click();
  await expect(page.getByText("클러스터가 없습니다")).toBeVisible();
  await page.getByRole("button", { name: "클러스터 만들기" }).first().click();
  await page.getByLabel("이름", { exact: true }).fill("prod");
  await page.getByLabel("버전", { exact: true }).selectOption(first);
  await page.getByText(project, { exact: true }).last().click();
  await page.getByLabel("워커 수", { exact: true }).fill("1");
  await shot("create");
  let since = Date.now();
  await page.getByRole("button", { name: "만들기", exact: true }).click();
  const ready = page.getByRole("table").getByText("준비됨", { exact: true });
  const running = page.getByText("실행 중", { exact: true });
  const long = { timeout: 15 * 60 * 1000 };
  await expect(page).toHaveURL(/\/kubernetes\/k8s-/);
  await shot("creating");
  await expect(ready).toHaveCount(1, long);
  await expect(running).toBeVisible();
  took("a cluster with one worker", since);
  await shot("running");
  const id = page.url().split("/").pop() ?? "";

  const refused = await request.delete(`/api/v1/admin/projects/${project}`);
  console.log(`delete its project: ${refused.status()} ${await refused.text()}`);
  expect(refused.status()).toBe(409);

  const dialog = page.getByRole("dialog");
  await page.getByRole("button", { name: "kubeconfig 받기" }).click();
  const downloading = page.waitForEvent("download");
  await dialog.getByRole("button", { name: "받기", exact: true }).click();
  const file = await downloading;
  expect(file.suggestedFilename()).toBe("prod.yaml");
  const config = await readFile(await file.path(), "utf8");
  const { privateIp } = (await (await request.get(`${api}/kubernetes-clusters/${id}`)).json()).data;
  expect(config.includes(`server: https://${privateIp}:6443`)).toBe(true); // not its text, should it fail: it is a secret
  await file.delete();

  since = Date.now();
  await page.getByRole("button", { name: "워커 수 변경" }).click();
  await dialog.getByRole("spinbutton").fill("2");
  await dialog.getByRole("button", { name: "변경", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(ready).toHaveCount(2, long);
  took("a second worker", since);

  since = Date.now();
  await page.getByRole("button", { name: "업그레이드", exact: true }).click();
  await expect(dialog.getByText(`${first} → ${next}`)).toBeVisible();
  await dialog.getByRole("button", { name: "업그레이드" }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByText("업그레이드 중에는 바꿀 수 없습니다")).toBeVisible();
  await expect(page.getByRole("button", { name: "워커 수 변경" })).toBeDisabled();
  await shot("upgrading");
  await expect(page.getByRole("table").getByText(next, { exact: true })).toHaveCount(2, { timeout: 25 * 60 * 1000 });
  await expect(page.getByRole("table").getByText(first, { exact: true })).toHaveCount(0, long);
  await expect(running).toBeVisible(long);
  await expect(ready).toHaveCount(2, long);
  took("an upgrade with two workers", since);
  await shot("upgraded");

  since = Date.now();
  await page.getByRole("button", { name: "삭제", exact: true }).click();
  await dialog.getByRole("button", { name: "1개 삭제" }).click();
  await expect(page).toHaveURL(/\/kubernetes$/);
  await expect(page.getByText("클러스터가 없습니다")).toBeVisible(long);
  took("deleting", since);
});
