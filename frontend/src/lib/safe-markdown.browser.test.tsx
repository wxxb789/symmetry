import { cleanup, render } from "@solidjs/testing-library";
import type { JSX } from "@solidjs/web";
import { flush } from "solid-js";
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { commands } from "vitest/browser";
import { RowBody } from "../workroom/rows.tsx";
import { requestHighlight, type HighlightResult } from "./highlighter.ts";
import { HOSTILE_EVENT, HOSTILE_MARKDOWN, HOSTILE_SNIPPET } from "./hostile-fixture.ts";
import { exportSanitizedHtml, Markdown, safeHref } from "./safe-markdown.tsx";
import { SearchSnippet } from "./search-snippet.tsx";

declare global {
  interface Window {
    __pwned?: number;
  }
}

declare module "vitest/browser" {
  interface BrowserCommands {
    /** Starts recording every request and WebSocket the page attempts (Playwright, all origins). */
    startRequestLog: () => Promise<void>;
    readRequestLog: (until?: string) => Promise<string[]>;
  }
}

/** Every write to an HTML-parsing sink, with the kind of object written to. */
const sinkWrites: { readonly target: string; readonly value: string }[] = [];
const restore: (() => void)[] = [];

function trap(proto: object, name: string): void {
  const descriptor = Object.getOwnPropertyDescriptor(proto, name);
  if (descriptor === undefined) return;
  // Re-invoked with the element as `this`.
  // eslint-disable-next-line @typescript-eslint/unbound-method
  const original = (descriptor.set ?? descriptor.value) as (this: object, ...args: unknown[]) => unknown;
  const wrapped = function (this: object, ...args: unknown[]) {
    sinkWrites.push({ target: this.constructor.name, value: args.map(String).join(" ") });
    return original.apply(this, args);
  };
  Object.defineProperty(proto, name, descriptor.set === undefined ? { ...descriptor, value: wrapped } : { ...descriptor, set: wrapped });
  restore.push(() => Object.defineProperty(proto, name, descriptor));
}

beforeAll(async () => {
  // Warm the highlighter Worker and its grammar so the request log sees only content-driven traffic.
  const { promise, resolve } = Promise.withResolvers<HighlightResult>();
  const { cached } = requestHighlight("warmup", "ts", "const warm = 1;", resolve);
  expect(cached === undefined ? await promise : cached).not.toBeNull();
  trap(Element.prototype, "innerHTML");
  trap(Element.prototype, "outerHTML");
  trap(ShadowRoot.prototype, "innerHTML");
  trap(HTMLIFrameElement.prototype, "srcdoc");
  trap(Element.prototype, "insertAdjacentHTML");
  trap(Element.prototype, "setHTMLUnsafe");
  trap(ShadowRoot.prototype, "setHTMLUnsafe");
  trap(Range.prototype, "createContextualFragment");
  trap(Document.prototype, "write");
  trap(Document.prototype, "writeln");
  trap(DOMParser.prototype, "parseFromString");
});

afterAll(() => {
  for (const undo of restore.toReversed()) undo();
});

beforeEach(async () => {
  sinkWrites.length = 0;
  await commands.startRequestLog();
});

let sentinels = 0;

const isOwnModule = (entry: string): boolean => entry.startsWith(`script ${window.location.origin}/`) && entry.includes("/node_modules/");

/**
 * Every request the content caused so far: after two frames a sentinel is fetched, and once the log shows it,
 * anything requested before it is in the log too. Vite serving the app's own dependency modules to the
 * highlighter Worker can be logged late, so those are not content requests.
 */
async function contentRequests(): Promise<string[]> {
  flush();
  for (let i = 0; i < 2; i += 1) await new Promise((resolve) => requestAnimationFrame(resolve));
  sentinels += 1;
  const url = new URL(`/portal/sentinel-${String(sentinels)}`, window.location.href).href;
  await fetch(url);
  const log = await commands.readRequestLog(`fetch ${url}`);
  return log.filter((entry) => !entry.includes("/portal/sentinel-") && !isOwnModule(entry));
}

/**
 * Renders untrusted content twice. The first render may only create Solid's static templates (compile-time
 * markup in <template> elements); the second must write no HTML-parsing sink at all. `ready` names what the
 * content renders asynchronously, so those templates are created by the first render too.
 */
async function renderInert(ui: () => JSX.Element, ready?: string): Promise<HTMLElement> {
  const settle = async (root: Element): Promise<void> => {
    flush();
    if (ready !== undefined) await vi.waitFor(() => expect(root.querySelector(ready)).not.toBeNull());
  };
  await settle(render(ui).container);
  expect(sinkWrites.filter((write) => write.target !== "HTMLTemplateElement")).toEqual([]);
  cleanup();
  sinkWrites.length = 0;
  const { container } = render(ui);
  await settle(container);
  return container;
}

function expectInertTree(root: Element): void {
  for (const element of root.querySelectorAll("*")) {
    expect(element.namespaceURI).toBe("http://www.w3.org/1999/xhtml");
    expect(["SCRIPT", "IFRAME", "IMG", "OBJECT", "EMBED", "FORM", "INPUT", "STYLE", "LINK", "META", "BASE", "TEMPLATE"]).not.toContain(element.tagName);
    for (const attribute of element.attributes) {
      expect(attribute.name.startsWith("on")).toBe(false);
      expect(attribute.value.toLowerCase()).not.toMatch(/^\s*(javascript|data|vbscript):/);
    }
  }
}

const hrefsIn = (root: Element) => [...root.querySelectorAll("a[href]")].map((a) => a.getAttribute("href"));
const SAFE_HOSTILE_LINKS = ["https://example.com/docs", "/portal/workrooms/42", "mailto:ops@example.com"];

describe("untrusted content", () => {
  it("is watched by a request log and sink traps that do record", async () => {
    const beacon = new URL("/portal/beacon-probe", window.location.href).href;
    expect(navigator.sendBeacon(beacon, "x")).toBe(true);
    document.createElement("div").innerHTML = "<b>probe</b>";
    expect(await commands.readRequestLog(`ping ${beacon}`)).toContain(`ping ${beacon}`);
    expect(sinkWrites).toEqual([{ target: "HTMLDivElement", value: "<b>probe</b>" }]);
  });

  it("renders hostile markdown and snippets as inert text", async () => {
    const root = await renderInert(
      () => (
        <>
          <Markdown source={HOSTILE_MARKDOWN} blockKey="hostile" />
          <SearchSnippet text={HOSTILE_SNIPPET.text} spans={HOSTILE_SNIPPET.spans} />
        </>
      ),
      // Both fences are highlighted off the main thread.
      ".code-well + .code-well .shiki-token",
    );
    expectInertTree(root);
    expect(hrefsIn(root)).toEqual(SAFE_HOSTILE_LINKS);
    for (const anchor of root.querySelectorAll("a")) expect(anchor.getAttribute("rel")).toBe("noopener noreferrer");
    for (const literal of ["<script>window.__pwned = 1</script>", "<math><mi", '+<img src="https://evil.example/d.gif"', "<mark>held</mark>"]) {
      expect(root.textContent).toContain(literal);
    }
    for (const element of root.querySelectorAll<HTMLElement>("*")) {
      element.dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
      if (element.tagName !== "A") element.click();
    }
    expect(await contentRequests()).toEqual([]);
    expect(sinkWrites).toEqual([]);
    expect(window.__pwned).toBeUndefined();
  });

  it("labels an event row from its structured author, never from its text", async () => {
    const root = await renderInert(() => (
      <RowBody model={{ kind: "event", key: HOSTILE_EVENT.id, seq: HOSTILE_EVENT.seq, event: HOSTILE_EVENT }} streamText={undefined} rowKey={HOSTILE_EVENT.id} />
    ));
    expectInertTree(root);
    expect(root.querySelector("article")?.getAttribute("aria-label")).toBe("Agent · Codex");
    expect(root.querySelector("article .text-label-sm")?.textContent).toBe("Agent · Codex");
    expect(root.textContent).toContain("<script>window.__pwned = 1</script>");
    expect(await contentRequests()).toEqual([]);
    expect(window.__pwned).toBeUndefined();
  });

  it("is sanitized for copy and export without being inserted into the page", async () => {
    const before = document.body.innerHTML;
    sinkWrites.length = 0;
    const html = exportSanitizedHtml(HOSTILE_MARKDOWN);
    // Inspected in a parsed document that is never attached.
    const exported = new DOMParser().parseFromString(html, "text/html").body;
    expectInertTree(exported);
    expect(hrefsIn(exported)).toEqual(SAFE_HOSTILE_LINKS);
    expect(document.body.innerHTML).toBe(before);
    expect(await contentRequests()).toEqual([]);
  });
});

describe("link allowlist", () => {
  it.each([
    ["https://example.com/a", "https://example.com/a"],
    ["http://example.com/a", "http://example.com/a"],
    [" mailto:ops@example.com ", "mailto:ops@example.com"],
    ["/portal/workrooms/42/../43?tab=diff#e7", "/portal/workrooms/43?tab=diff#e7"],
    ["javascript:alert(1)", null],
    [" JaVaScRiPt:alert(1)", null],
    ["data:text/html,<script>alert(1)</script>", null],
    ["vbscript:msgbox(1)", null],
    ["file:///etc/passwd", null],
    ["relative/path", null],
    ["//evil.example/x", null],
    ["/\\evil.example/x", null],
    ["/portal", null],
    ["/portal/..", null],
    ["/portal/../../etc", null],
    ["/portal/%2e%2e/outside", null],
    ["/portal/.%2E/outside", null],
  ])("maps %j to %j", (href, expected) => {
    expect(safeHref(href)).toBe(expected);
  });
});
