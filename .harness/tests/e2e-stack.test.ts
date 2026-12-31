import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { test } from "bun:test";
import { endpointsFor } from "../../e2e/ports.ts";
import { E2eStack } from "../../e2e/stack.ts";
import { fakeCommand, tempDirs, until } from "./support.ts";

const tempDir = tempDirs();
const LOG_BYTES = 3 * 1024 * 1024;

test("teardown is shared, ends background commands before compose down, and keeps the whole compose log", async () => {
  const bin = tempDir();
  const state = tempDir();
  const artifacts = tempDir();
  fakeCommand(
    bin,
    "docker",
    `import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
     const args = process.argv.slice(2);
     const at = (name) => ${JSON.stringify(state)} + "/" + name;
     if (args.includes("admit")) {
       writeFileSync(at("background"), String(process.pid));
       setInterval(() => {}, 1000);
     } else if (args.includes("down")) {
       let alive = true;
       try { process.kill(Number(readFileSync(at("background"), "utf8")), 0); } catch { alive = false; }
       appendFileSync(at("down"), alive ? "background-alive\\n" : "background-gone\\n");
     } else if (args.includes("logs")) {
       process.stdout.write("first line\\n" + "x".repeat(${String(LOG_BYTES)}) + "\\nlast line\\n");
     }`,
  );
  const saved = { PATH: process.env.PATH, E2E_ARTIFACT_DIR: process.env.E2E_ARTIFACT_DIR };
  process.env.PATH = `${bin}${path.delimiter}${saved.PATH ?? ""}`;
  process.env.E2E_ARTIFACT_DIR = artifacts;
  try {
    const stack = new E2eStack("symmetry-test", tempDir(), endpointsFor({ control: 1, mockControl: 2, mockProxy: 3 }));
    const background = stack.admitWorkroom("0193ad20-1234-7abc-8def-0123456789ab");
    await until(() => existsSync(path.join(state, "background")), "the background command");

    await stack.collectArtifacts("failure");
    const log = readdirSync(artifacts).find((file) => file.endsWith("-compose.log"));
    assert.ok(log);
    const content = readFileSync(path.join(artifacts, log), "utf8");
    assert.ok(statSync(path.join(artifacts, log)).size > LOG_BYTES);
    assert.ok(content.startsWith("first line") && content.includes("last line"));

    await Promise.all([stack.stop(), stack.stop()]);
    await stack.stop();
    assert.equal(readFileSync(path.join(state, "down"), "utf8"), "background-gone\n");
    assert.equal((await background).code, null);
  } finally {
    process.env.PATH = saved.PATH;
    if (saved.E2E_ARTIFACT_DIR === undefined) delete process.env.E2E_ARTIFACT_DIR;
    else process.env.E2E_ARTIFACT_DIR = saved.E2E_ARTIFACT_DIR;
  }
}, 30_000);
