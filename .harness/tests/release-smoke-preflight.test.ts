import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { test } from "bun:test";
import {
  parseArgs,
  parseDaemonVersion,
  parseEnvironmentFile,
  run,
  startResidentServe,
  tagCommand,
  validateCommit,
  validateEnvironment,
  validateVersion,
  verifyControlVersion,
  verifyDaemonIdentity,
} from "../../scripts/release/live-entra-smoke.ts";
import { fakeCommand, isAlive, tempDirs, until } from "./support.ts";

const tempDir = tempDirs();

const environment: Record<string, string> = {
  DATABASE_URL: "postgresql://u:p@db.internal/s?sslmode=require",
  PHX_HOST: "symmetry.corp.test",
  SECRET_KEY_BASE: "a-real-secret",
  SYMMETRY_PUBLIC_ORIGIN: "https://symmetry.corp.test",
  ENTRA_TENANT_ID: "11111111-2222-3333-4444-555555555555",
  ENTRA_CLIENT_ID: "66666666-7777-8888-9999-000000000000",
  SYMMETRY_CLOAK_PRIMARY_KEY_ID: "k1",
  SYMMETRY_CLOAK_PRIMARY_KEY: Buffer.alloc(32, 7).toString("base64"),
  SYMMETRY_TLS_CERT_FILE: "tls.crt",
  SYMMETRY_TLS_KEY_FILE: "tls.key",
};
const problemKeys = (override: Record<string, string>): string[] =>
  validateEnvironment(new Map(Object.entries({ ...environment, ...override }))).map((problem) => problem.key);

test("the dotenv parser keeps later '=' characters, strips matching quotes and skips comments", () => {
  assert.deepEqual(
    Object.fromEntries(parseEnvironmentFile('# c\r\n\nexport A="x=y"\nB=\'q\'\nC=u?m=1\nD="open\n=bad\nplain')),
    { A: "x=y", B: "q", C: "u?m=1", D: '"open' },
  );
});

test("a production environment needs every key, a matching origin, real secrets and a known TLS mode", () => {
  assert.deepEqual(problemKeys({}), []);
  for (const key of Object.keys(environment)) assert.deepEqual(problemKeys({ [key]: " " }).includes(key), true, key);
  for (const mode of ["acme-http", "acme-dns", "tailscale"]) {
    assert.deepEqual(problemKeys({ SYMMETRY_TLS_MODE: mode, SYMMETRY_TLS_CERT_FILE: "", SYMMETRY_TLS_KEY_FILE: "" }), [], mode);
  }
  const cases: Array<[Record<string, string>, string]> = [
    [{ SYMMETRY_TLS_MODE: "nginx" }, "SYMMETRY_TLS_MODE"],
    [{ PHX_HOST: "other.test" }, "PHX_HOST"],
    [{ SYMMETRY_PUBLIC_ORIGIN: "http://symmetry.corp.test" }, "SYMMETRY_PUBLIC_ORIGIN"],
    [{ SYMMETRY_PUBLIC_ORIGIN: "https://" }, "SYMMETRY_PUBLIC_ORIGIN"],
    [{ ENTRA_TENANT_ID: "tenant" }, "ENTRA_TENANT_ID"],
    [{ ENTRA_CLIENT_ID: "00000000-0000-0000-0000-000000000000" }, "ENTRA_CLIENT_ID"],
    [{ SECRET_KEY_BASE: "change-me" }, "SECRET_KEY_BASE"],
    [{ DATABASE_URL: "postgresql://db.example.com/s" }, "DATABASE_URL"],
    [{ SYMMETRY_CLOAK_PRIMARY_KEY: "not base64!" }, "SYMMETRY_CLOAK_PRIMARY_KEY"],
    [{ SYMMETRY_CLOAK_PRIMARY_KEY: Buffer.alloc(16, 7).toString("base64") }, "SYMMETRY_CLOAK_PRIMARY_KEY"],
    [{ SYMMETRY_CLOAK_PRIMARY_KEY: Buffer.alloc(32).toString("base64") }, "SYMMETRY_CLOAK_PRIMARY_KEY"],
    [{ SYMMETRY_DEV_AUTH_BYPASS: "1" }, "SYMMETRY_DEV_AUTH_BYPASS"],
  ];
  for (const [override, key] of cases) assert.deepEqual(problemKeys(override), [key], JSON.stringify(override));
});

test("releases are 0.x.y and the tag command names a real commit", () => {
  assert.equal(validateVersion(" v0.4.1 "), "0.4.1");
  for (const version of ["1.0.0", "2.0.0", "0.3", "0.3.0-alpha.1"]) assert.throws(() => validateVersion(version), /0\.x\.y/, version);
  assert.equal(validateCommit("ABC1234"), "abc1234");
  assert.equal(tagCommand("0.4.1", "abc1234"), 'git tag -s v0.4.1 abc1234 -m "Symmetry v0.4.1" && git push origin v0.4.1');
  assert.match(tagCommand("0.4.1", null), /<HEAD_SHA>/);
  for (const commit of ["<HEAD_SHA>", "abc", "xyz1234"]) assert.throws(() => tagCommand("0.4.1", commit), /hex commit/, commit);
  const args = parseArgs(["--version", "v0.4.1", "--dry-run", "--no-start"]);
  assert.ok(args.mode === "run");
  assert.deepEqual([args.options.version, args.options.enrollTimeoutSeconds, args.options.start], ["0.4.1", 900, false]);
});

test("the daemon and Control under test must report the release subject", () => {
  const head = "abc1234def";
  const identity = (output: string) => verifyDaemonIdentity(parseDaemonVersion(output), "0.4.1", head);
  assert.equal(identity("symmetryd 0.4.1 (commit abc1234, built today)").commit, "abc1234");
  assert.equal(identity("symmetryd 0.4.1-dev").commit, null);
  const cases: Array<[string, RegExp]> = [
    ["symmetryd 0.4.2 (commit abc1234)", /reports version/],
    ["symmetryd 0.4.1", /no commit metadata/],
    ["symmetryd 0.4.1-dev (commit fff0000)", /does not match/],
    ["other 0.4.1", /unrecognized identity/],
  ];
  for (const [output, problem] of cases) assert.throws(() => identity(output), problem, output);
  assert.equal(verifyControlVersion({ version: "0.4.1" }, "0.4.1"), "0.4.1");
  assert.throws(() => verifyControlVersion({}, "0.4.1"), /did not report a version/);
  assert.throws(() => verifyControlVersion({ version: "0.4.0" }, "0.4.1"), /not the revision/);
});

test("a failing smoke step throws with its label and output", async () => {
  await assert.rejects(
    run("enroll step", process.execPath, ["-e", "console.log('why it broke'); process.exit(4)"]),
    /^ProcessFailure: enroll step: .* exited 4\nwhy it broke/s,
  );
});

test("the resident daemon is stopped after success, early exit and readiness timeout", async () => {
  const daemon = fakeCommand(
    tempDir(),
    "symmetryd",
    `import { existsSync, writeFileSync } from "node:fs";
     const [command, , state] = process.argv.slice(2);
     const mode = process.env.FAKE_MODE;
     if (command === "serve") {
       if (mode === "exit") { console.error("state is locked"); process.exit(3); }
       writeFileSync(state, String(process.pid));
       setInterval(() => {}, 1000);
     } else if (mode === "ready" && existsSync(state)) console.log("resident: running");`,
  );
  const serve = (mode: string, readyTimeoutMs?: number) => {
    const state = path.join(tempDir(), "state");
    return { state, handle: startResidentServe(daemon, state, { ...process.env, FAKE_MODE: mode }, readyTimeoutMs) };
  };
  const stopped = async (state: string) => {
    const pid = Number(readFileSync(state, "utf8"));
    await until(() => !isAlive(pid), "the resident daemon to die");
  };

  // Independent daemons, so the three outcomes wait out their polls and kills together.
  await Promise.all([
    (async () => {
      const ready = serve("ready");
      const handle = await ready.handle;
      assert.ok(isAlive(Number(readFileSync(ready.state, "utf8"))));
      await handle.stop();
      await stopped(ready.state);
    })(),
    assert.rejects(serve("exit").handle, /exited before it was ready: state is locked/),
    (async () => {
      const silent = serve("silent", 2_000);
      await assert.rejects(silent.handle, /did not become ready/);
      assert.ok(existsSync(silent.state), "the resident daemon had started");
      await stopped(silent.state);
    })(),
  ]);
}, 30_000);
