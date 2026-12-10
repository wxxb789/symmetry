import * as v from "valibot";
import { afterEach, describe, expect, it, vi } from "vitest";
import { requestJson } from "./api.ts";
import { WIRE_MAX_BYTES } from "./wire-json.ts";

const Ok = v.object({ ok: v.boolean() });
const MIB = 1024 * 1024;

afterEach(() => {
  vi.unstubAllGlobals();
});

/** A body streamed in 1 MiB chunks; records how many chunks the reader pulled. */
function streamedBody(chunks: number, failAt?: number): { body: ReadableStream<Uint8Array>; pulled: () => number } {
  let pulled = 0;
  const body = new ReadableStream<Uint8Array>({
    pull(controller) {
      if (pulled === failAt) {
        controller.error(new TypeError("connection reset"));
        return;
      }
      if (pulled === chunks) {
        controller.close();
        return;
      }
      pulled += 1;
      controller.enqueue(new Uint8Array(MIB).fill(0x20));
    },
  });
  return { body, pulled: () => pulled };
}

describe("requestJson", () => {
  it("stops reading an oversized streamed body at the cap instead of buffering it", async () => {
    const stream = streamedBody(64);
    vi.stubGlobal("fetch", () => Promise.resolve(new Response(stream.body, { status: 200 })));
    expect(await requestJson(Ok, "/api/x")).toEqual({ ok: false, error: { kind: "too_large" } });
    expect(stream.pulled()).toBeLessThanOrEqual(WIRE_MAX_BYTES / MIB + 2);
  });

  it("refuses a declared oversized body without reading it", async () => {
    const stream = streamedBody(1);
    vi.stubGlobal("fetch", () => Promise.resolve(new Response(stream.body, { status: 200, headers: { "content-length": String(WIRE_MAX_BYTES + 1) } })));
    expect(await requestJson(Ok, "/api/x")).toEqual({ ok: false, error: { kind: "too_large" } });
    expect(stream.pulled()).toBeLessThanOrEqual(1);
  });

  it("turns a body read that fails or is aborted after the headers into a typed error", async () => {
    vi.stubGlobal("fetch", () => Promise.resolve(new Response(streamedBody(4, 2).body, { status: 200 })));
    expect(await requestJson(Ok, "/api/x")).toEqual({ ok: false, error: { kind: "network" } });
    const controller = new AbortController();
    const aborting = new ReadableStream<Uint8Array>({
      start(stream) {
        stream.enqueue(new TextEncoder().encode('{"ok":'));
        controller.signal.addEventListener("abort", () => stream.error(new DOMException("aborted", "AbortError")));
      },
    });
    vi.stubGlobal("fetch", () => Promise.resolve(new Response(aborting, { status: 200 })));
    const pending = requestJson(Ok, "/api/x", { signal: controller.signal });
    controller.abort();
    expect(await pending).toEqual({ ok: false, error: { kind: "aborted" } });
  });

  it("decodes a body that fits", async () => {
    vi.stubGlobal("fetch", () => Promise.resolve(new Response('{"ok":true}', { status: 200 })));
    expect(await requestJson(Ok, "/api/x")).toEqual({ ok: true, data: { ok: true } });
  });
});
