import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { expect } from "@playwright/test";
import type { Page } from "@playwright/test";

const axe = readFileSync(createRequire(import.meta.url).resolve("axe-core/axe.min.js"), "utf8");

// shot looks at the screen as it is now: axe finds nothing wrong for those who use a screen reader or see little, and with
// SHOTS set to a folder there is a picture of it. One browser is enough for axe, as it reads what the page says.
export async function shot(page: Page, name: string) {
  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/${name}.png`, fullPage: true });
  }
  if (page.context().browser()?.browserType().name() !== "chromium") {
    return;
  }
  await page.evaluate(axe);
  const found = await page.evaluate(async () => {
    type Violation = { id: string; nodes: Array<{ target: unknown; failureSummary: string }> };
    type Axe = { run: (options: object) => Promise<{ violations: Violation[] }> };
    const { axe } = window as unknown as { axe: Axe };
    const { violations } = await axe.run({ resultTypes: ["violations"] });
    return violations.flatMap(({ id, nodes }) => nodes.map((node) => `${id} ${node.target}: ${node.failureSummary}`));
  });
  expect(found, `axe on ${name}`).toEqual([]);
}
