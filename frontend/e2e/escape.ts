import type { Page } from "@playwright/test";

// slowRendering makes the page draw as a busy computer does. React ends what a dialog that is gone had begun, its
// listening for keys too, in the same go when drawing took less than 5 ms, and else in a later one. Here it always takes
// longer, and the later one is late. To be called before the page opens.
export async function slowRendering(page: Page) {
  await page.addInitScript(() => {
    const create = Document.prototype.createElement;
    Document.prototype.createElement = function (this: Document, ...args: unknown[]) {
      for (const end = performance.now() + 1; performance.now() < end; );
      return (create as (...args: unknown[]) => HTMLElement).apply(this, args);
    } as typeof create;
    const post = MessagePort.prototype.postMessage;
    MessagePort.prototype.postMessage = function (this: MessagePort, ...args: unknown[]) {
      setTimeout(() => (post as (...args: unknown[]) => void).apply(this, args), 50);
    };
  });
}

// escapeWith presses Esc in the very moment that something comes to the page, before the page has done anything more. The
// function it returns tells whether that has been.
export async function escapeWith(page: Page, selector: string) {
  await page.evaluate((selector) => {
    const watch = new MutationObserver(() => {
      if (document.querySelector(selector)) {
        watch.disconnect();
        document.body.dataset.escaped = selector;
        (document.activeElement ?? document.body).dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
      }
    });
    watch.observe(document.body, { childList: true, subtree: true });
  }, selector);
  return () => page.evaluate((selector) => document.body.dataset.escaped === selector, selector);
}
