import { cleanup, render } from "@solidjs/testing-library";
import type { JSX } from "@solidjs/web";
import { flush } from "solid-js";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { commands } from "vitest/browser";
import "../styles/app.css";
import { RowBody } from "../workroom/rows.tsx";
import { requestHighlight, type HighlightResult } from "./highlighter.ts";
import { HOSTILE_EVENT, HOSTILE_MARKDOWN, HOSTILE_PROTOTYPE_FRAME, HOSTILE_SNIPPET, HOSTILE_WIRE_FRAME } from "./hostile-fixture.ts";
import { portalPath } from "./portal-path.ts";
import { exportSanitizedHtml, Markdown, safeHref } from "./safe-markdown.tsx";
import { SearchSnippet } from "./search-snippet.tsx";
import { decodeWire } from "./wire-json.ts";
import { SequencedFrame } from "./wire-schemas.ts";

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

function trapSetter(proto: object, prop: string): void {
  const descriptor = Object.getOwnPropertyDescriptor(proto, prop);
  if (descriptor?.set === undefined) return;
  // Re-invoked with the element as `this` below.
  // eslint-disable-next-line @typescript-eslint/unbound-method
  const original = descriptor.set;
  Object.defineProperty(proto, prop, {
    ...descriptor,
    set(this: object, value: unknown) {
      sinkWrites.push({ target: this.constructor.name, value: String(value) });
      original.call(this, value);
    },
  });
  restore.push(() => Object.defineProperty(proto, prop, descriptor));
}

function trapMethod(proto: object, name: string): void {
  const original: unknown = Reflect.get(proto, name);
  if (typeof original !== "function") return;
  Object.defineProperty(proto, name, {
    configurable: true,
    writable: true,
    value(this: object, ...args: unknown[]) {
      sinkWrites.push({ target: `${this.constructor.name}.${name}`, value: args.map(String).join(" ") });
      return (original as (...a: unknown[]) => unknown).apply(this, args);
    },
  });
  restore.push(() => Object.defineProperty(proto, name, { configurable: true, writable: true, value: original }));
}

beforeAll(async () => {
  // Warm the highlighter Worker (module and grammars) so the request log below sees only content-driven traffic.
  const { promise, resolve } = Promise.withResolvers<HighlightResult>();
  const { cached } = requestHighlight("warmup", "ts", "const warm = 1;", resolve);
  expect(cached === undefined ? await promise : cached).not.toBeNull();
  trapSetter(Element.prototype, "innerHTML");
  trapSetter(Element.prototype, "outerHTML");
  trapSetter(ShadowRoot.prototype, "innerHTML");
  trapSetter(HTMLIFrameElement.prototype, "srcdoc");
  trapMethod(Element.prototype, "insertAdjacentHTML");
  trapMethod(Element.prototype, "setHTMLUnsafe");
  trapMethod(ShadowRoot.prototype, "setHTMLUnsafe");
  trapMethod(Range.prototype, "createContextualFragment");
  trapMethod(Document.prototype, "write");
  trapMethod(Document.prototype, "writeln");
  trapMethod(DOMParser.prototype, "parseFromString");
});

afterAll(() => {
  for (const undo of restore.toReversed()) undo();
});

beforeEach(async () => {
  sinkWrites.length = 0;
  await commands.startRequestLog();
});

afterEach(() => {
  cleanup();
});

async function settle(): Promise<void> {
  flush();
  for (let i = 0; i < 3; i += 1) {
    const { promise, resolve } = Promise.withResolvers<undefined>();
    requestAnimationFrame(() => resolve(undefined));
    await promise;
  }
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, 300);
  await promise;
}

/**
 * Renders untrusted content twice. The first render may only create Solid's static templates (compile-time
 * markup in <template> elements); the second must write no HTML-parsing sink at all. No network request or
 * WebSocket of any origin may be attempted.
 */
async function renderInert(ui: () => JSX.Element): Promise<HTMLElement> {
  const wrapped = (): JSX.Element => <div data-testid="hostile">{ui()}</div>;
  render(wrapped);
  await settle();
  expect(sinkWrites.filter((write) => write.target !== "HTMLTemplateElement")).toEqual([]);
  cleanup();
  sinkWrites.length = 0;
  const view = render(wrapped);
  await settle();
  expect(sinkWrites).toEqual([]);
  return view.getByTestId("hostile");
}

function expectInertTree(root: HTMLElement): void {
  for (const element of root.querySelectorAll("*")) {
    expect(element.namespaceURI).toBe("http://www.w3.org/1999/xhtml");
    expect(["SCRIPT", "IFRAME", "IMG", "OBJECT", "EMBED", "FORM", "INPUT", "STYLE", "LINK", "META", "BASE", "TEMPLATE"]).not.toContain(element.tagName);
    for (const attribute of element.attributes) {
      expect(attribute.name.startsWith("on")).toBe(false);
      expect(attribute.value.toLowerCase()).not.toMatch(/^\s*(javascript|data|vbscript):/);
    }
  }
}

describe("hostile content renders inert", () => {
  it("positive control: the request log records a same-origin beacon and the sink trap records a write", async () => {
    const background = new URL("/portal/request-log-background", window.location.href);
    const beacon = new URL("/portal/beacon-probe", window.location.href);
    await fetch(background);
    expect(navigator.sendBeacon(beacon.href, "x")).toBe(true);
    document.createElement("div").innerHTML = "<b>probe</b>";
    // The controls must be observed even when Vite is still serving other resources.
    const beaconEntry = `ping ${beacon.href}`;
    expect(await commands.readRequestLog(beaconEntry)).toEqual(expect.arrayContaining([
      `fetch ${background.href}`,
      beaconEntry,
    ]));
    expect(sinkWrites).toEqual([{ target: "HTMLDivElement", value: "<b>probe</b>" }]);
  });

  it("markdown, links, images, raw HTML, SVG, MathML and code/diff fences", async () => {
    const root = await renderInert(() => (
      <>
        <Markdown source={HOSTILE_MARKDOWN} blockKey="hostile" />
        <SearchSnippet text={HOSTILE_SNIPPET.text} spans={HOSTILE_SNIPPET.spans} />
      </>
    ));
    expectInertTree(root);
    const hrefs = [...root.querySelectorAll("a")].map((a) => a.getAttribute("href"));
    expect(hrefs).toEqual(["https://example.com/docs", "/portal/workrooms/42", "mailto:ops@example.com"]);
    for (const anchor of root.querySelectorAll("a")) expect(anchor.getAttribute("rel")).toBe("noopener noreferrer");
    expect(root.textContent).toContain("<script>window.__pwned = 1</script>");
    expect(root.textContent).toContain("<math><mi");
    expect(root.textContent).toContain('+<img src="https://evil.example/d.gif"');
    expect(root.querySelectorAll("mark")).toHaveLength(2);
    for (const element of root.querySelectorAll<HTMLElement>("*")) {
      element.dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
      if (element.tagName !== "A") element.click();
    }
    await settle();
    expect(window.__pwned).toBeUndefined();
    expect(sinkWrites).toEqual([]);
    expect(await commands.readRequestLog()).toEqual([]);
  });

  it("attribution comes from structured fields, never from message text", async () => {
    const root = await renderInert(() => <RowBody model={{ kind: "event", key: HOSTILE_EVENT.id, seq: HOSTILE_EVENT.seq, event: HOSTILE_EVENT }} streamText={undefined} rowKey={HOSTILE_EVENT.id} />);
    const article = root.querySelector("article");
    expect(article?.getAttribute("aria-label")).toBe("Agent · Codex");
    expect(article?.querySelector(".text-label-sm")?.textContent).toBe("Agent · Codex");
    expect(window.__pwned).toBeUndefined();
    expect(await commands.readRequestLog()).toEqual([]);
  });

  it("a decoded wire frame with __proto__ / constructor keys reaches the row inert", async () => {
    expect(decodeWire(SequencedFrame, HOSTILE_PROTOTYPE_FRAME)).toMatchObject({ ok: false, error: { code: "schema" } });
    const decoded = decodeWire(SequencedFrame, HOSTILE_WIRE_FRAME);
    if (!decoded.ok || decoded.data.kind !== "message") throw new Error("hostile frame did not decode as a message");
    const frame = decoded.data;
    expect(Object.getPrototypeOf(frame.payload)).toBe(Object.prototype);
    expect(Object.keys(frame.payload)).toEqual(["body", "dispositions"]);
    expect(Object.getPrototypeOf(frame.payload.dispositions)).toBe(Object.prototype);
    const dispositions = frame.payload.dispositions ?? {};
    expect(Object.hasOwn(dispositions, "__proto__")).toBe(false);
    expect(Object.hasOwn(dispositions, "constructor")).toBe(false);
    expect(({} as Record<string, unknown>)["polluted"]).toBeUndefined();
    expect(({} as Record<string, unknown>)["isAdmin"]).toBeUndefined();
    const root = await renderInert(() => <RowBody model={{ kind: "event", key: frame.id, seq: frame.seq, event: frame }} streamText={undefined} rowKey={frame.id} />);
    expectInertTree(root);
    expect(root.querySelector("article")?.getAttribute("aria-label")).toBe("Agent · Codex");
    expect(root.textContent).toContain("Prototype body <img src=x onerror=window.__pwned=1>");
    expect(window.__pwned).toBeUndefined();
    expect(await commands.readRequestLog()).toEqual([]);
  });

  it("allowlists link schemes and normalized portal paths, and sanitizes copy/export HTML once with DOMPurify", async () => {
    expect(safeHref("javascript:alert(1)")).toBeNull();
    expect(safeHref(" JaVaScRiPt:alert(1)")).toBeNull();
    expect(safeHref("data:text/html,<script>alert(1)</script>")).toBeNull();
    expect(safeHref("vbscript:msgbox(1)")).toBeNull();
    expect(safeHref("//evil.example/x")).toBeNull();
    for (const escape of ["/portal/../../etc", "/portal/..", "/portal/%2e%2e/outside", "/portal/.%2E/outside", "/\\evil.example/x", "/portal"]) {
      expect(safeHref(escape), escape).toBeNull();
      expect(portalPath(escape), escape).toBeNull();
    }
    expect(safeHref("/portal/workrooms/42/../43?tab=diff#e7")).toBe("/portal/workrooms/43?tab=diff#e7");
    expect(safeHref("https://example.com/a")).toBe("https://example.com/a");
    // The audited sanitizer is the one sanctioned HTML parser; its output is never inserted.
    const html = exportSanitizedHtml(HOSTILE_MARKDOWN);
    // Inspected in an inert parsed document (never attached), not by matching escaped text.
    const exported = new DOMParser().parseFromString(html, "text/html").body;
    expectInertTree(exported);
    expect([...exported.querySelectorAll("a[href]")].map((a) => a.getAttribute("href"))).toEqual(["https://example.com/docs", "/portal/workrooms/42", "mailto:ops@example.com"]);
    expect(await commands.readRequestLog()).toEqual([]);
  });
});
