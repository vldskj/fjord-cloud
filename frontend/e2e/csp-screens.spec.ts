import { expect, test } from "@playwright/test";
import type { Page } from "@playwright/test";

// What the Content-Security-Policy of nginx stops, and that the consoles work with it. The other *-screens tests run
// under it too: scripts/tests/serve-web.sh logs what it stops, and CI fails when that is anything but the "csp-test"
// here.
const createdAt = "2026-12-28T00:00:00Z";
const vm = {
  id: "p-web", projectId: "p", name: "web", status: "Running", imageId: "i", machineTypeId: "small", cpu: 1, memoryBytes: 2 ** 30,
  rootDiskBytes: 2 ** 31, volumes: [], createdAt,
};

async function open(page: Page, path: string) {
  await page.addInitScript(() => {
    window.localStorage.setItem("fjord-language", "ko");
    const stopped: string[] = [];
    (window as unknown as { stopped: string[] }).stopped = stopped;
    document.addEventListener("securitypolicyviolation", (event) => stopped.push(`${event.effectiveDirective} ${event.blockedURI}`));
  });
  await page.route("**/api/v1/**", (route) => {
    const at = new URL(route.request().url()).pathname.replace("/api/v1", "");
    const all: Record<string, unknown> = {
      "/auth/me": { id: "jun", displayName: "Jun", role: "user", mustChangePassword: false },
      "/projects": [{ id: "p", name: "P", description: "", createdAt }],
      "/projects/p/vms": [vm],
      "/projects/p/vms/p-web": { virtualMachine: vm, runtimeStatus: "Running", consoleAvailable: true, failureReason: "", failureMessage: "", events: [], conditions: [] },
      "/projects/p/vms/p-web/console": { available: true, inUse: false, screenInUse: false, message: "" },
      "/projects/p/vms/p-web/console/log": { log: "booted\n" },
    };
    return at === "/health"
      ? route.fulfill({ json: { status: "ok", vpcNetworking: true, snapshots: true, keyPairs: true } })
      : route.fulfill({ json: { data: all[at] ?? [] } });
  });
  const answer = await page.goto(path);
  expect(answer!.headers()["content-security-policy"], "run this against scripts/tests/serve-web.sh, not vite").toContain("default-src 'none'");
}

const stopped = (page: Page) => page.evaluate(() => (window as unknown as { stopped: string[] }).stopped);

test("nothing written into the page runs, and nothing goes elsewhere", async ({ page }) => {
  await open(page, "/projects/p/vms?csp-test");
  await expect(page.getByRole("row", { name: /web/ })).toBeVisible();
  expect(await stopped(page)).toEqual([]);
  const ran = await page.evaluate(async () => {
    const ran: string[] = [];
    (window as unknown as { ran: string[] }).ran = ran;
    const script = document.createElement("script");
    script.textContent = "/* csp-test */ window.ran.push('script')";
    document.body.append(script);
    const image = document.createElement("div");
    image.innerHTML = `<img src="data:image/png;base64,csp-test" onerror="/* csp-test */ window.ran.push('handler')">`;
    document.body.append(image);
    const other = document.createElement("script");
    other.src = "http://192.0.2.1/csp-test.js";
    document.body.append(other);
    await fetch("http://192.0.2.1/csp-test").catch(() => undefined);
    try {
      new WebSocket("ws://192.0.2.1/csp-test");
    } catch {
      // Some browsers throw.
    }
    const base = document.createElement("base");
    base.href = "http://192.0.2.1/csp-test/";
    document.head.append(base);
    const frame = document.createElement("iframe");
    frame.src = "http://192.0.2.1/csp-test";
    document.body.append(frame);
    await new Promise((done) => setTimeout(done, 300));
    return ran;
  });
  expect(ran).toEqual([]);
  const directives = new Set((await stopped(page)).map((line) => line.split(" ")[0]));
  expect([...directives].sort()).toEqual(["base-uri", "connect-src", "frame-src", "script-src-attr", "script-src-elem"]);
});

test("the consoles' own WebSocket is let through", async ({ page }) => {
  await open(page, "/projects/p/vms");
  await page.evaluate(
    () =>
      new Promise((done) => {
        const socket = new WebSocket(`ws://${window.location.host}/api/v1/projects/p/vms/p-web/console/stream`);
        socket.onerror = done; // there is no API behind it
        socket.onopen = done;
      }),
  );
  expect(await stopped(page)).toEqual([]);
});

test("the serial console shows, and takes what is typed and pasted", async ({ page }) => {
  let got = "";
  await page.routeWebSocket(/console\/stream/, (ws) => {
    ws.onMessage((message) => {
      got += message.toString();
    });
    ws.send(Buffer.from("\u001b[31mweb login:\u001b[0m "));
  });
  await open(page, "/projects/p/vms/p-web/console");
  await expect(page.getByText("연결됨")).toBeVisible();
  const line = page.locator(".xterm-rows").getByText("web login:");
  await expect(line).toBeVisible();
  // The colours come from a style that xterm writes into the page.
  expect(await line.evaluate((element) => getComputedStyle(element).color)).not.toBe(await page.locator(".xterm-rows").evaluate((element) => getComputedStyle(element).color));
  await page.evaluate(() => {
    const text = document.createElement("textarea");
    text.id = "to-copy";
    text.value = "pasted";
    document.body.append(text);
    text.select();
  });
  await page.keyboard.press("ControlOrMeta+C");
  await page.evaluate(() => document.getElementById("to-copy")!.remove());
  await page.locator(".xterm-screen").click();
  await page.keyboard.type("ls");
  await page.keyboard.press("ControlOrMeta+V");
  await expect.poll(() => got).toContain("lspasted");
  if (process.platform !== "darwin") {
    await page.keyboard.press("Control+Shift+V");
    await expect.poll(() => got).toContain("lspastedpasted");
  }
  await page.keyboard.press("Control+C");
  await expect.poll(() => got).toMatch(/pasted\u0003$/);
  await page.getByRole("button", { name: "^V" }).click();
  await expect.poll(() => got).toMatch(/\u0003\u0016$/);
  expect(await stopped(page)).toEqual([]);
});

// serveScreen puts a VNC server into the page that has one picture to show, as a JPEG, and a cursor. (noVNC does not take
// the WebSocket that routeWebSocket makes.)
function serveScreen() {
  const u16 = (...values: number[]) => values.flatMap((value) => [(value >> 8) & 255, value & 255]);
  const u32 = (value: number) => [...u16(value >>> 16), ...u16(value & 0xffff)];
  const picture = () => {
    const canvas = document.createElement("canvas");
    canvas.width = canvas.height = 16;
    const context = canvas.getContext("2d")!;
    context.fillStyle = "rgb(200, 30, 30)";
    context.fillRect(0, 0, 16, 16);
    const jpeg = [...atob(canvas.toDataURL("image/jpeg").split(",")[1])].map((c) => c.charCodeAt(0));
    return [...u16(0, 0, 16, 16), ...u32(7), 0x90, (jpeg.length & 127) | 128, ((jpeg.length >> 7) & 127) | 128, jpeg.length >> 14, ...jpeg];
  };
  const cursor = [...u16(1, 1, 4, 4), ...u32(-239 >>> 0), ...Array.from({ length: 64 }, () => 255), 240, 240, 240, 240];
  const steps = [
    () => [1, 1], // no password
    () => u32(0),
    () => [...u16(16, 16), 32, 24, 0, 1, ...u16(255, 255, 255), 16, 8, 0, 0, 0, 0, ...u32(3), 119, 101, 98],
    () => [0, 0, ...u16(2), ...cursor, ...picture()],
  ];
  const real = window.WebSocket;
  function Screen(this: Record<string, unknown>, url: string, protocols?: string[]) {
    if (!url.endsWith("/vnc")) {
      return new real(url, protocols);
    }
    const tell = (bytes: number[]) => (this.onmessage as (event: object) => void)({ data: new Uint8Array(bytes).buffer });
    Object.assign(this, { binaryType: "", protocol: "", readyState: 1, onopen: null, onmessage: null, onerror: null, onclose: null, close: () => undefined });
    this.send = () => {
      const next = steps.shift();
      if (next) {
        setTimeout(() => tell(next()));
      }
    };
    setTimeout(() => {
      (this.onopen as () => void)();
      tell([..."RFB 003.008\n"].map((c) => c.charCodeAt(0)));
    });
  }
  window.WebSocket = Object.assign(Screen, { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 }) as unknown as typeof WebSocket;
}

test("a VM's screen shows its pictures and its cursor", async ({ page }) => {
  await page.addInitScript(serveScreen);
  await open(page, "/projects/p/vms/p-web");
  await page.getByRole("tab", { name: "콘솔" }).click();
  await page.getByRole("radiogroup", { name: "콘솔" }).getByText("화면", { exact: true }).click();
  await expect(page.getByText("연결됨")).toBeVisible();
  const canvas = page.getByTestId("screen").locator("canvas");
  await expect
    .poll(() => canvas.evaluate((element) => (element as HTMLCanvasElement).getContext("2d")!.getImageData(8, 8, 1, 1).data[0]))
    .toBeGreaterThan(150);
  await canvas.hover();
  await expect.poll(() => canvas.evaluate((element) => element.style.cursor)).toContain("url(");
  expect(await stopped(page)).toEqual([]);
});

test("files are saved", async ({ page }) => {
  await open(page, "/projects/p/vms/p-web/console");
  const saving = page.waitForEvent("download");
  await page.getByRole("button", { name: /내려받기|저장/ }).click();
  expect((await saving).suggestedFilename()).toContain("web");
  expect(await stopped(page)).toEqual([]);
});
