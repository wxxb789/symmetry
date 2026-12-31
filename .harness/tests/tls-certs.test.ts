import assert from "node:assert/strict";
import { X509Certificate } from "node:crypto";
import { readdirSync, readFileSync } from "node:fs";
import process from "node:process";
import { test } from "bun:test";
import postgresTlsChecks from "../checks/postgres-tls.ts";
import { runTlsModeLoad } from "../checks/traefik-gateway.ts";
import { MissingToolError } from "../lib/process.ts";
import { mintCertificateAuthority, mintServerCertificate } from "../lib/tls-certs.ts";
import { runTraefikEdgeSmoke } from "../lib/traefik-edge.ts";
import { fakeContext, tempDirs } from "./support.ts";

const tempDir = tempDirs();

test("a server certificate names DNS and IP hosts, takes the first as CN and leaves no request files", async () => {
  const directory = tempDir();
  const authority = await mintCertificateAuthority(directory, "ca");
  const server = await mintServerCertificate(directory, "server", authority, ["db.test", "127.0.0.1"]);
  const certificate = new X509Certificate(readFileSync(server.cert));
  assert.equal(certificate.subject, "CN=db.test");
  assert.equal(certificate.subjectAltName, "DNS:db.test, IP Address:127.0.0.1");
  assert.ok(certificate.verify(new X509Certificate(readFileSync(authority.cert)).publicKey));
  assert.deepEqual(readdirSync(directory).filter((file) => /\.(csr|ext)$/.test(file)), []);
}, 30_000);

test("certificate fixtures leave no temporary directory when openssl is unavailable", async () => {
  const temp = tempDir();
  const context = fakeContext(undefined, {});
  const fixtures: Array<[string, () => unknown]> = [
    ["PostgreSQL TLS fixture", () => postgresTlsChecks[0]!.run(context)],
    ["Traefik edge smoke", () => runTraefikEdgeSmoke(context, "image", [])],
    ["Traefik TLS mode load", () => runTlsModeLoad(context)],
  ];
  // Read each key from process.env itself: a spread copy keeps Windows' `Path` spelling and loses `PATH`.
  const saved = ["PATH", "TEMP", "TMP", "TMPDIR"].map((key) => [key, process.env[key]] as const);
  Object.assign(process.env, { PATH: "", TEMP: temp, TMP: temp, TMPDIR: temp });
  try {
    for (const [label, start] of fixtures) {
      await assert.rejects(async () => start(), MissingToolError, label);
      assert.deepEqual(readdirSync(temp), [], label);
    }
  } finally {
    for (const [key, value] of saved) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
  }
});
