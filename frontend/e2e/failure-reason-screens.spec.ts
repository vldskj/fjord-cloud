import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";
import { messages } from "../src/i18n";
import { shot } from "./shot";

// A failed image, snapshot and revert say why in a phrase of their code, and in the API's own words to admins only.
// Somebody who is no admin is sent the code where the words were, as the API does.
const GiB = 1024 ** 3;
const createdAt = "2026-12-31T05:20:00Z";
const ko = messages.ko;

const failures = {
  image: { words: "Unable to connect to http data source: expected status code 200, got 404. Status: 404 Not Found", code: "IMAGE_URL_NOT_FOUND" },
  snapshot: { words: "failed to take snapshot of the volume: failed to create archive for snapshot: exit status 1", code: "SNAPSHOT_COPY_FAILED" },
  revert: { words: "Claim Lost", code: "REVERT_DISK_LOST" },
};

async function serve(page: Page, role: "admin" | "user") {
  const said = (f: { words: string; code: string }) => (role === "admin" ? f.words : f.code);
  const image = { id: "img-1", projectId: "p", name: "ubuntu", osType: "linux", scope: "project", format: "disk", status: "Failed",
    statusMessage: said(failures.image), statusReason: failures.image.code, createdAt };
  const snapshot = { id: "s1", projectId: "p", name: "before", source: "volume", volumeId: "d", volumeName: "data-1", sizeBytes: 20 * GiB,
    status: "Failed", statusMessage: said(failures.snapshot), statusReason: failures.snapshot.code, holdsDisk: true, createdAt };
  const volume = { id: "d", projectId: "p", name: "data-1", sizeBytes: 20 * GiB, status: "Available", revertError: said(failures.revert),
    revertReason: failures.revert.code, createdAt };
  const answers: Record<string, unknown> = {
    "/projects": [{ id: "p", name: "Platform" }],
    "images": [image],
    "snapshots": [snapshot],
    "snapshots/s1": snapshot,
    "volumes": [volume],
    "volumes/d": volume,
  };
  await page.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await page.route("**/api/v1/**", async (route) => {
    const path = new URL(route.request().url()).pathname.replace("/api/v1", "").replace("/projects/p/", "");
    if (path === "/health") {
      return route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, backups: false } });
    }
    if (path === "/auth/me") {
      return route.fulfill({ json: { data: { id: "minji", displayName: "김민지", role, mustChangePassword: false } } });
    }
    return route.fulfill({ json: { data: path in answers ? answers[path] : [] } });
  });
}

for (const role of ["user", "admin"] as const) {
  test(`a failed image, snapshot and revert say why to ${role === "admin" ? "an admin" : "a member"}`, async ({ page }) => {
    await serve(page, role);
    const own = (words: string) => expect(page.getByText(words)).toHaveCount(role === "admin" ? 1 : 0);

    await page.goto("/projects/p/images");
    await expect(page.getByText(ko.imgFailedReason.replace("{reason}", ko.whyIMAGE_URL_NOT_FOUND))).toBeVisible();
    await own(failures.image.words); // under the phrase, not only under the pointer
    await expect(page.getByText(failures.image.code)).toHaveCount(0);
    await shot(page, `image-failed-${role}`);

    await page.goto("/projects/p/snapshots/s1");
    const alert = page.getByRole("alert").filter({ hasText: ko.snapFailedTitle });
    await expect(alert).toContainText(ko.whySNAPSHOT_COPY_FAILED);
    await own(failures.snapshot.words);
    await expect(page.getByText(failures.snapshot.code)).toHaveCount(0);
    await shot(page, `snapshot-failed-${role}`);

    await page.goto("/projects/p/volumes/d");
    const revert = page.getByRole("status").filter({ hasText: ko.revertFailedTitle });
    await expect(revert).toContainText(ko.whyREVERT_DISK_LOST);
    await own(failures.revert.words);
    await expect(page.getByText(failures.revert.code)).toHaveCount(0);
  });
}
