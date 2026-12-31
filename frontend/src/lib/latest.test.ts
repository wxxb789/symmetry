import { describe, expect, it } from "vitest";
import type { ApiResult } from "./api.ts";
import { createLatest, type Settled } from "./latest.ts";

/** A read the test resolves by hand, recording its abort signal. */
function heldRead() {
  const reply = Promise.withResolvers<ApiResult<string>>();
  const seen: AbortSignal[] = [];
  const read = (signal: AbortSignal) => {
    seen.push(signal);
    return reply.promise;
  };
  return { read, seen, resolve: (data: string) => reply.resolve({ ok: true, data }), fail: () => reply.resolve({ ok: false, error: { kind: "network" } }) };
}

describe("createLatest", () => {
  it("starts the read synchronously and settles the current one", async () => {
    const settled: Settled<string>[] = [];
    const held = heldRead();
    const done = createLatest().run("Load inbox", held.read, (result) => settled.push(result));
    expect(held.seen).toHaveLength(1);
    held.resolve("data");
    await done;
    expect(settled).toEqual([{ ok: true, data: "data" }]);
  });

  it("prefixes a failure with the read's context", async () => {
    const settled: Settled<string>[] = [];
    await createLatest().run<string>("Load inbox", () => Promise.resolve({ ok: false, error: { kind: "too_large" } }), (result) => settled.push(result));
    expect(settled).toEqual([{ ok: false, message: "Load inbox: response exceeded size budget." }]);
  });

  it("aborts a superseded read and never settles it, even when it answers last", async () => {
    const settled: Settled<string>[] = [];
    const latest = createLatest();
    const older = heldRead();
    const newer = heldRead();
    const first = latest.run("x", older.read, (result) => settled.push(result));
    const second = latest.run("x", newer.read, (result) => settled.push(result));
    expect(older.seen[0]?.aborted).toBe(true);
    newer.resolve("new");
    older.fail();
    await Promise.all([first, second]);
    expect(settled).toEqual([{ ok: true, data: "new" }]);
  });

  it.each(["cancelled", "stamp-advanced"])("never settles a %s read", async (how) => {
    let epoch = 0;
    const latest = createLatest(() => epoch);
    const held = heldRead();
    const settled: Settled<string>[] = [];
    const done = latest.run("x", held.read, (result) => settled.push(result));
    if (how === "cancelled") latest.cancel();
    else epoch += 1;
    held.resolve("stale");
    await done;
    expect(settled).toEqual([]);
  });
});
