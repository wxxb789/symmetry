// Gate 5 hostile-content fixture (frontend-solid2-ui-dx.md §1.1): untrusted markdown,
// links, code, search snippets and spoofed attribution must render inert — no script
// execution, no network beacons, no untrusted string reaching an HTML sink.
import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import "../styles/app.css";
import { RowBody } from "../workroom/rows.tsx";
import { exportSanitizedHtml, Markdown, safeHref } from "./safe-markdown.tsx";
import { SearchSnippet } from "./search-snippet.tsx";
import { HOSTILE_EVENT, HOSTILE_MARKDOWN, HOSTILE_SNIPPET } from "./hostile-fixture.ts";

declare global {
  interface Window {
    __pwned?: number;
  }
}

const sinkWrites: string[] = [];
const restore: (() => void)[] = [];

function trapSetter(proto: object, prop: string): void {
  const descriptor = Object.getOwnPropertyDescriptor(proto, prop);
  if (descriptor?.set === undefined) return;
  // Re-invoked with the element as `this` below.
  // eslint-disable-next-line @typescript-eslint/unbound-method
  const original = descriptor.set;
  Object.defineProperty(proto, prop, {
    ...descriptor,
    set(this: unknown, value: unknown) {
      sinkWrites.push(String(value));
      original.call(this, value);
    },
  });
  restore.push(() => Object.defineProperty(proto, prop, descriptor));
}

function trapMethod<T extends object>(proto: T, name: keyof T & string): void {
  const original = proto[name];
  if (typeof original !== "function") return;
  Object.defineProperty(proto, name, {
    configurable: true,
    writable: true,
    value(this: unknown, ...args: unknown[]) {
      sinkWrites.push(args.map(String).join(" "));
      return (original as (...a: unknown[]) => unknown).apply(this, args);
    },
  });
  restore.push(() => Object.defineProperty(proto, name, { configurable: true, writable: true, value: original }));
}

const MARKERS = ["pwned", "evil.example", "onerror", "javascript:"];
const hostileSinkWrites = (): string[] => sinkWrites.filter((value) => MARKERS.some((marker) => value.includes(marker)));
const foreignRequests = (): string[] =>
  performance
    .getEntriesByType("resource")
    .map((entry) => entry.name)
    .filter((name) => !name.startsWith(window.location.origin));

beforeAll(() => {
  trapSetter(Element.prototype, "innerHTML");
  trapSetter(Element.prototype, "outerHTML");
  trapSetter(HTMLIFrameElement.prototype, "srcdoc");
  trapMethod(Element.prototype, "insertAdjacentHTML");
  trapMethod(Range.prototype, "createContextualFragment");
  trapMethod(Document.prototype, "write");
  trapMethod(DOMParser.prototype, "parseFromString");
  performance.clearResourceTimings();
});

afterAll(() => {
  for (const undo of restore.toReversed()) undo();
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

describe("hostile content renders inert", () => {
  it("markdown, links, images, raw HTML and code fences", async () => {
    const view = render(() => (
      <div data-testid="hostile">
        <Markdown source={HOSTILE_MARKDOWN} blockKey="hostile" />
        <SearchSnippet text={HOSTILE_SNIPPET.text} spans={HOSTILE_SNIPPET.spans} />
      </div>
    ));
    await settle();
    const root = view.getByTestId("hostile");
    for (const element of root.querySelectorAll("*")) {
      // Dangerous elements: none may exist, whatever the source said.
      expect(["SCRIPT", "IFRAME", "IMG", "OBJECT", "EMBED", "FORM", "INPUT", "STYLE", "LINK", "META", "BASE"]).not.toContain(element.tagName);
      for (const attribute of element.attributes) {
        expect(attribute.name.startsWith("on")).toBe(false);
        expect(attribute.value.toLowerCase()).not.toMatch(/^\s*(javascript|data|vbscript):/);
      }
    }
    const hrefs = [...root.querySelectorAll("a")].map((a) => a.getAttribute("href"));
    expect(hrefs).toEqual(["https://example.com/docs", "/portal/workrooms/42", "mailto:ops@example.com"]);
    for (const anchor of root.querySelectorAll("a")) expect(anchor.getAttribute("rel")).toBe("noopener noreferrer");
    expect(root.textContent).toContain("<script>window.__pwned = 1</script>");
    expect(root.querySelectorAll("mark")).toHaveLength(2);
    // Interact: hover and click everything; nothing executes or navigates away.
    for (const element of root.querySelectorAll<HTMLElement>("*")) {
      element.dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
      if (element.tagName !== "A") element.click();
    }
    await settle();
    expect(window.__pwned).toBeUndefined();
    expect(foreignRequests()).toEqual([]);
    expect(hostileSinkWrites()).toEqual([]);
  });

  it("attribution comes from structured fields, never from message text", async () => {
    const view = render(() => <RowBody model={{ kind: "event", key: HOSTILE_EVENT.id, seq: HOSTILE_EVENT.seq, event: HOSTILE_EVENT }} streamText={undefined} rowKey={HOSTILE_EVENT.id} />);
    await settle();
    const article = view.getByRole("article");
    expect(article.getAttribute("aria-label")).toBe("Agent · Codex");
    expect(article.querySelector(".text-label-sm")?.textContent).toBe("Agent · Codex");
    expect(window.__pwned).toBeUndefined();
    expect(foreignRequests()).toEqual([]);
    expect(hostileSinkWrites()).toEqual([]);
  });

  it("allowlists link schemes and sanitizes the copy/export HTML once with DOMPurify", () => {
    expect(safeHref("javascript:alert(1)")).toBeNull();
    expect(safeHref(" JaVaScRiPt:alert(1)")).toBeNull();
    expect(safeHref("data:text/html,<script>alert(1)</script>")).toBeNull();
    expect(safeHref("vbscript:msgbox(1)")).toBeNull();
    expect(safeHref("//evil.example/x")).toBeNull();
    expect(safeHref("/portal/../../etc")).toBe("/portal/../../etc");
    expect(safeHref("https://example.com/a")).toBe("https://example.com/a");
    const html = exportSanitizedHtml(HOSTILE_MARKDOWN);
    expect(html).not.toMatch(/<script|<img|<iframe|<svg|<style|<form|\son\w+=|href="(?!https:|mailto:|\/portal\/)/i);
    expect(html).toContain('href="https://example.com/docs"');
  });
});
