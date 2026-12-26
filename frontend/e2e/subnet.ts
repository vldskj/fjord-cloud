import { expect } from "@playwright/test";
import type { APIRequestContext, Page } from "@playwright/test";

const base = "/api/v1/projects/platform/networks";

export type TestSubnet = { networkId: string; subnetId: string };

// makeSubnet makes a VPC with a private subnet for the VMs of a test that is not about networks. There is none on a
// cluster without VPC networking, where VMs go on the default network.
export async function makeSubnet(request: APIRequestContext, name: string): Promise<TestSubnet | undefined> {
  if ((await (await request.get("/api/v1/health")).json()).vpcNetworking === false) {
    return undefined;
  }
  const net = `10.${90 + (Date.now() % 6)}`; // as someSubnet in backend/e2e: before the cluster's service range
  const response = await request.post(base, {
    data: { name, cidr: `${net}.0.0/16`, subnets: [{ name: "a", cidr: `${net}.1.0/24`, type: "private" }] },
  });
  expect(response.status(), await response.text()).toBe(201);
  const networkId = (await response.json()).data.id;
  return { networkId, subnetId: `${networkId}-a` };
}

// deleteSubnet deletes what makeSubnet made. Its VMs must be deleted already, but may still be shutting down.
export async function deleteSubnet(request: APIRequestContext, made: TestSubnet | undefined) {
  if (!made) {
    return;
  }
  for (const path of [`${base}/${made.networkId}/subnets/${made.subnetId}`, `${base}/${made.networkId}`]) {
    await expect
      .poll(async () => [204, 404].includes((await request.delete(path)).status()), { timeout: 5 * 60 * 1000, intervals: [3000] })
      .toBeTruthy();
  }
}

// pickSubnet picks it on the page that creates a VM, which starts with the project's first one.
export async function pickSubnet(page: Page, made: TestSubnet | undefined) {
  if (made) {
    await page.getByLabel("VPC", { exact: true }).selectOption(made.networkId);
    await expect(page.getByRole("radiogroup", { name: "서브넷" }).getByRole("radio")).toBeChecked();
  }
}
