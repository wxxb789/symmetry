import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import { DAEMON_SCHEMA_DIR, GENERATED_SCHEMA_DIR } from "./lib/contracts.ts";
import { formatGo } from "./lib/go.ts";

test("the daemon's embedded schemas are byte-identical copies of the generated ones, with no extras", () => {
  const files = fs.readdirSync(GENERATED_SCHEMA_DIR).sort();
  assert.ok(files.length > 0);
  assert.deepEqual(fs.readdirSync(DAEMON_SCHEMA_DIR).sort(), files);
  const differing = files.filter(
    (file) => !fs.readFileSync(path.join(GENERATED_SCHEMA_DIR, file)).equals(fs.readFileSync(path.join(DAEMON_SCHEMA_DIR, file))),
  );
  assert.deepEqual(differing, []);
});

test("generated Go larger than the default capture bound is formatted without truncation", async () => {
  const lines = Array.from({ length: 60_000 }, (_, index) => `var  value${String(index)} = ${String(index)}`);
  const source = `package gen\n${lines.join("\n")}\n`;
  assert.ok(source.length > 1_048_576);
  const formatted = await formatGo(source);
  assert.ok(formatted.startsWith("package gen\n"), formatted.slice(0, 80));
  assert.ok(formatted.endsWith("var value59999 = 59999\n"), formatted.slice(-80));
});
