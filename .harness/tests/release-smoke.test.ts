import assert from "node:assert/strict";
import { test } from "bun:test";
import { fetchWithTimeout, runSmokeRelease } from "../checks/smoke-release.ts";
import { fakeContext, processResult, tempDirs } from "./support.ts";

const tempDir = tempDirs();

test("a response whose body stalls is aborted at the deadline", async () => {
  const server = Bun.serve({
    port: 0,
    fetch: () => new Response(new ReadableStream({ start: (controller) => controller.enqueue(new TextEncoder().encode("partial")) })),
  });
  try {
    await assert.rejects(fetchWithTimeout(`http://127.0.0.1:${String(server.port)}/`, {}, 50), { name: "AbortError" });
  } finally {
    await server.stop(true);
  }
});

test("every failed release smoke names its log directory", async () => {
  const context = fakeContext(async () => processResult({ code: 1, stderr: "build exploded" }));
  // A failing command, and a precondition whose own message knows nothing about logs.
  for (const [skipBuild, message] of [[false, /control image build failed\nbuild exploded/], [true, /SYMMETRY_CONTROL_IMAGE is required/]] as const) {
    const logDir = tempDir();
    await assert.rejects(runSmokeRelease(context, { logDir, skipBuild }), (error: Error) => {
      assert.match(error.message, message);
      assert.ok(error.message.includes(logDir), error.message);
      return true;
    });
  }
});
