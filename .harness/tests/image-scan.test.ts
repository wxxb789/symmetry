import assert from "node:assert/strict";
import { test } from "bun:test";
import { inspectImageTar } from "../lib/image-scan.ts";

interface TarEntry {
  path: string;
  data?: string | Uint8Array;
  typeflag?: string;
}

function tarHeader(path: string, size: number, typeflag: string): Uint8Array {
  const header = new Uint8Array(512);
  const encoder = new TextEncoder();
  header.set(encoder.encode(path).subarray(0, 100), 0);
  header.set(encoder.encode("0000644\0"), 100);
  header.set(encoder.encode("0000000\0"), 108);
  header.set(encoder.encode("0000000\0"), 116);
  header.set(encoder.encode(`${size.toString(8).padStart(11, "0")}\0`), 124);
  header.set(encoder.encode("00000000000\0"), 136);
  header[156] = typeflag.charCodeAt(0);
  header.set(encoder.encode("ustar\0"), 257);
  header.set(encoder.encode("00"), 263);
  for (let index = 148; index < 156; index += 1) header[index] = 32;
  let sum = 0;
  for (const byte of header) sum += byte;
  header.set(encoder.encode(`${sum.toString(8).padStart(6, "0")}\0 `), 148);
  return header;
}

function buildTar(entries: readonly TarEntry[]): Uint8Array {
  const encoder = new TextEncoder();
  const chunks: Uint8Array[] = [];
  for (const entry of entries) {
    const data = typeof entry.data === "string" ? encoder.encode(entry.data) : (entry.data ?? new Uint8Array());
    const typeflag = entry.typeflag ?? (entry.data === undefined ? "5" : "0");
    chunks.push(tarHeader(entry.path, data.byteLength, typeflag));
    if (data.byteLength > 0) {
      chunks.push(data);
      const pad = (512 - (data.byteLength % 512)) % 512;
      if (pad > 0) chunks.push(new Uint8Array(pad));
    }
  }
  chunks.push(new Uint8Array(1024));
  const length = chunks.reduce((total, chunk) => total + chunk.byteLength, 0);
  const out = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

function concatBytes(...chunks: readonly Uint8Array[]): Uint8Array {
  const length = chunks.reduce((total, chunk) => total + chunk.byteLength, 0);
  const out = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

function paxRecord(key: string, value: string): Uint8Array {
  const encoder = new TextEncoder();
  const body = encoder.encode(` ${key}=${value}\n`);
  let length = body.byteLength + 1;
  let digits = String(length);
  while (digits.length + body.byteLength !== length) {
    length = digits.length + body.byteLength;
    digits = String(length);
  }
  return concatBytes(encoder.encode(digits), body);
}

test("image inspection accepts a runtime filesystem without java or Quint", () => {
  const tar = buildTar([
    { path: "app/bin/symmetry_control" },
    { path: "app/bin/symmetry_control", data: "#!/bin/sh\nexec erl\n" },
    { path: "app/releases/0.3.0/elixir" },
    { path: "usr/lib/erlang/erts-16/bin/beam.smp" },
    { path: "usr/share/ca-certificates/ca-certificates.crt" },
  ]);
  assert.deepEqual(inspectImageTar(tar), []);
});

test("must-fail: image inspection detects a planted java binary and a planted Quint package", () => {
  const tar = buildTar([
    { path: "usr/lib/jvm/temurin-25-jdk/bin/java", data: "ELF java\n" },
    { path: "app/node_modules/@informalsystems/quint/package.json", data: '{"name":"@informalsystems/quint"}\n' },
  ]);
  const violations = inspectImageTar(tar);
  assert.ok(
    violations.some((violation) => violation.kind === "java" && violation.path === "usr/lib/jvm/temurin-25-jdk/bin/java"),
    `expected java violation, got ${JSON.stringify(violations)}`,
  );
  assert.ok(
    violations.some(
      (violation) =>
        violation.kind === "quint" && violation.path === "app/node_modules/@informalsystems/quint/package.json",
    ),
    `expected quint violation, got ${JSON.stringify(violations)}`,
  );
});

test("must-fail: image inspection detects a Quint binary and a manifest dependency mention", () => {
  const binary = inspectImageTar(buildTar([{ path: "usr/local/bin/quint", data: "#!/usr/bin/env node\n" }]));
  assert.ok(binary.some((violation) => violation.kind === "quint" && violation.path === "usr/local/bin/quint"));
  const manifest = inspectImageTar(
    buildTar([{ path: "workspace/package.json", data: '{"devDependencies":{"@informalsystems/quint":"0.35.0"}}\n' }]),
  );
  assert.ok(manifest.some((violation) => violation.kind === "quint" && violation.path === "workspace/package.json"));
});

test("must-fail: image inspection follows a GNU longname path to a planted java binary", () => {
  const longPath = `usr/lib/${"nested/".repeat(18)}jvm/bin/java`;
  assert.ok(longPath.length > 100);
  const tar = buildTar([
    { path: "././@LongLink", typeflag: "L", data: `${longPath}\0` },
    { path: "usr/lib/truncated-header-path", data: "ELF java\n" },
  ]);
  const violations = inspectImageTar(tar);
  assert.ok(
    violations.some((violation) => violation.kind === "java" && violation.path === longPath),
    `expected java violation at ${longPath}, got ${JSON.stringify(violations)}`,
  );
});

test("must-fail: image inspection parses non-ASCII PAX paths by byte length", () => {
  const longPath = `app/${"é".repeat(48)}/@informalsystems/quint/package.json`;
  const pax = concatBytes(
    paxRecord("comment", "élan-".repeat(20)),
    paxRecord("path", longPath),
  );
  const tar = buildTar([
    { path: "PaxHeaders/entry", typeflag: "x", data: pax },
    { path: "app/truncated-header-path", data: '{"name":"@informalsystems/quint"}\n' },
  ]);
  const violations = inspectImageTar(tar);
  assert.ok(
    violations.some((violation) => violation.kind === "quint" && violation.path === longPath),
    `expected quint violation at ${longPath}, got ${JSON.stringify(violations)}`,
  );
});

test("must-fail: image inspection scans manifests larger than 2 MB for Quint references", () => {
  const padding = "x".repeat(2_100_000);
  const data = `{"devDependencies":{"@informalsystems/quint":"0.35.0"},"padding":"${padding}"}\n`;
  const violations = inspectImageTar(buildTar([{ path: "workspace/package.json", data }]));
  assert.ok(
    violations.some((violation) => violation.kind === "quint" && violation.path === "workspace/package.json"),
    `expected quarantined oversize manifest, got ${JSON.stringify(violations)}`,
  );
});
