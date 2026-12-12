import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { GROUPS } from "../check.ts";
import postgresTlsChecks from "../checks/postgres-tls.ts";
import { makeContext } from "../lib/process.ts";
import type { HarnessContext } from "../lib/types.ts";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

test("the containers group runs the PostgreSQL 18 TLS check", () => {
  assert.ok(GROUPS.containers?.includes("containers.pg18-tls"));
});

test("containers.pg18-tls skips with a boundary when Docker is unavailable", async () => {
  const check = postgresTlsChecks.find((entry) => entry.id === "containers.pg18-tls");
  assert.ok(check);
  const context: HarnessContext = {
    ...makeContext(ROOT),
    run: async (command, args = []) => ({
      command,
      args: [...args],
      code: 1,
      signal: null,
      stdout: "",
      stderr: "docker daemon unavailable",
      timedOut: false,
      durationMs: 1,
    }),
  };
  const outcome = await check.run(context);
  assert.equal(outcome.status, "SKIP");
  assert.match(outcome.detail ?? "", /docker daemon unavailable/);
});
