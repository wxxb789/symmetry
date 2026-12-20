import assert from "node:assert/strict";
import { test } from "bun:test";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { gzipSync, zstdCompressSync } from "node:zlib";
import {
  inspectImageTar,
  inspectImageTarFile,
  inspectSavedImageTar,
  inspectSavedImageTarFile,
} from "../lib/image-scan.ts";

interface TarEntry {
  path: string;
  data?: string | Uint8Array;
  typeflag?: string;
  linkname?: string;
  headerSize?: number;
}

function tarHeader(path: string, size: number, typeflag: string, linkname = ""): Uint8Array {
  const header = new Uint8Array(512);
  const encoder = new TextEncoder();
  header.set(encoder.encode(path).subarray(0, 100), 0);
  header.set(encoder.encode("0000644\0"), 100);
  header.set(encoder.encode("0000000\0"), 108);
  header.set(encoder.encode("0000000\0"), 116);
  header.set(encoder.encode(`${size.toString(8).padStart(11, "0")}\0`), 124);
  header.set(encoder.encode("00000000000\0"), 136);
  header[156] = typeflag.charCodeAt(0);
  if (linkname.length > 0) header.set(encoder.encode(linkname).subarray(0, 100), 157);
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
    chunks.push(tarHeader(entry.path, entry.headerSize ?? data.byteLength, typeflag, entry.linkname));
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

function setBase256Size(header: Uint8Array, value: number): void {
  header.fill(0, 124, 136);
  header[124] = 0x80;
  let remaining = value;
  for (let index = 135; index > 124; index -= 1) {
    header[index] = remaining % 256;
    remaining = Math.floor(remaining / 256);
  }
  if (remaining !== 0) throw new Error("test size does not fit in a base-256 tar header");
  for (let index = 148; index < 156; index += 1) header[index] = 32;
  let sum = 0;
  for (const byte of header) sum += byte;
  header.set(new TextEncoder().encode(`${sum.toString(8).padStart(6, "0")}\0 `), 148);
}

function buildBase256Tar(): Uint8Array {
  const encoder = new TextEncoder();
  const manifest = encoder.encode('{"dependencies":{"@informalsystems/quint":"0.35.0"}}\n');
  const manifestHeader = tarHeader("workspace/package.json", 0, "0");
  setBase256Size(manifestHeader, manifest.byteLength);
  const java = buildTar([{ path: "opt/temurin-25/bin/java", data: "ELF java\n" }]);
  const manifestPadding = (512 - (manifest.byteLength % 512)) % 512;
  return concatBytes(manifestHeader, manifest, new Uint8Array(manifestPadding), java);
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
  const data = `{"padding":"${padding}","devDependencies":{"@informalsystems/quint":"0.35.0"}}\n`;
  const violations = inspectImageTar(buildTar([{ path: "workspace/package.json", data }]));
  assert.ok(
    violations.some((violation) => violation.kind === "quint" && violation.path === "workspace/package.json"),
    `expected quarantined oversize manifest, got ${JSON.stringify(violations)}`,
  );
});

test("must-fail: image inspection follows symlink and hardlink targets to planted toolchains", () => {
  const tar = buildTar([
    { path: "usr/local/bin/runtime", typeflag: "2", linkname: "/opt/temurin-25/bin/java" },
    { path: "usr/local/bin/runtime-hard", typeflag: "1", linkname: "/opt/temurin-25/bin/javac" },
    { path: "app/bin/checker", typeflag: "2", linkname: "/opt/node_modules/@informalsystems/quint/dist/src/cli.js" },
    { path: "app/bin/checker-hard", typeflag: "1", linkname: "/opt/node_modules/@informalsystems/quint/package.json" },
  ]);
  assert.deepEqual(inspectImageTar(tar), [
    { kind: "java", path: "/opt/temurin-25/bin/java", reason: "java artifact java" },
    { kind: "java", path: "/opt/temurin-25/bin/javac", reason: "java artifact javac" },
    {
      kind: "quint",
      path: "/opt/node_modules/@informalsystems/quint/dist/src/cli.js",
      reason: "Quint package @informalsystems/quint",
    },
    {
      kind: "quint",
      path: "/opt/node_modules/@informalsystems/quint/package.json",
      reason: "Quint package @informalsystems/quint",
    },
  ]);
});

test("must-fail: image inspection follows GNU K long linknames and PAX linkpaths", () => {
  const longJavaLink = `/opt/${"nested/".repeat(18)}temurin-25/bin/java`;
  const longQuintLink = `/opt/${"nested/".repeat(18)}node_modules/@informalsystems/quint/dist/src/cli.js`;
  assert.ok(longJavaLink.length > 100 && longQuintLink.length > 100);
  const tar = buildTar([
    { path: "././@LongLink", typeflag: "K", data: `${longJavaLink}\0` },
    { path: "usr/local/bin/runtime", typeflag: "2", linkname: "truncated" },
    { path: "PaxHeaders/link", typeflag: "x", data: paxRecord("linkpath", longQuintLink) },
    { path: "app/bin/checker", typeflag: "2", linkname: "truncated" },
  ]);
  assert.deepEqual(inspectImageTar(tar), [
    { kind: "java", path: longJavaLink, reason: "java artifact java" },
    { kind: "quint", path: longQuintLink, reason: "Quint package @informalsystems/quint" },
  ]);
});

test("must-fail: image inspection honors a PAX size override when skipping entries", () => {
  const manifest = '{"dependencies":{"@informalsystems/quint":"0.35.0"}}\n';
  const pax = paxRecord("size", String(new TextEncoder().encode(manifest).byteLength));
  const tar = buildTar([
    { path: "PaxHeaders/package", typeflag: "x", data: pax },
    { path: "workspace/package.json", data: manifest, headerSize: 0 },
    { path: "opt/temurin-25/bin/java", data: "ELF java\n" },
  ]);
  assert.deepEqual(inspectImageTar(tar), [
    { kind: "java", path: "opt/temurin-25/bin/java", reason: "java artifact java" },
    { kind: "quint", path: "workspace/package.json", reason: "manifest references @informalsystems/quint" },
  ]);
});

test("must-fail: image inspection parses GNU base-256 binary sizes", () => {
  assert.deepEqual(inspectImageTar(buildBase256Tar()), [
    { kind: "java", path: "opt/temurin-25/bin/java", reason: "java artifact java" },
    { kind: "quint", path: "workspace/package.json", reason: "manifest references @informalsystems/quint" },
  ]);
});

test("must-fail: file-backed image inspection matches in-memory inspection on disk", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-image-scan-test-"));
  try {
    const tar = buildTar([
      { path: "usr/local/bin/runtime", typeflag: "2", linkname: "/opt/temurin-25/bin/java" },
      { path: "workspace/package.json", data: '{"devDependencies":{"@informalsystems/quint":"0.35.0"}}\n' },
    ]);
    const tarPath = path.join(dir, "rootfs.tar");
    writeFileSync(tarPath, tar);
    assert.deepEqual(inspectImageTarFile(tarPath), inspectImageTar(tar));
    assert.deepEqual(inspectImageTarFile(tarPath), [
      { kind: "java", path: "/opt/temurin-25/bin/java", reason: "java artifact java" },
      { kind: "quint", path: "workspace/package.json", reason: "manifest references @informalsystems/quint" },
    ]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("must-fail: image inspection fails closed on an empty tar archive", () => {
  assert.throws(() => inspectImageTar(new Uint8Array(0)), /empty tar archive/);
  assert.throws(() => inspectImageTar(new Uint8Array(1024)), /empty tar archive/);
});

test("must-fail: image inspection detects JAR and temurin/tla2tools artifacts outside jvm/jdk/jre segments", () => {
  const tar = buildTar([
    { path: "opt/tlc/tla2tools.jar", data: "PK\x03\x04" },
    { path: "opt/temurin-25-runtime/lib/server/libjsig.so", data: "ELF" },
  ]);
  const violations = inspectImageTar(tar);
  assert.ok(violations.some((v) => v.kind === "java" && v.path === "opt/tlc/tla2tools.jar"));
  assert.ok(violations.some((v) => v.kind === "java" && v.path === "opt/temurin-25-runtime/lib/server/libjsig.so"));
});

test("must-fail: saved image layer scan catches java/Quint planted in a lower layer and whiteout-deleted later", () => {
  const lowerLayer = buildTar([
    { path: "usr/local/bin/java", data: "ELF java\n" },
  ]);
  const upperLayer = buildTar([
    { path: "usr/local/bin/.wh.java", data: "" },
    { path: "app/bin/symmetry_control", data: "#!/bin/sh\n" },
    { path: "app/node_modules/@informalsystems/quint/package.json", data: '{"name":"@informalsystems/quint"}\n' },
  ]);
  const manifest = JSON.stringify([{ Config: "cfg.json", Layers: ["blobs/layer1.tar", "blobs/layer2.tar.gz"] }]);
  const savedTar = buildTar([
    { path: "manifest.json", data: manifest },
    { path: "blobs/layer1.tar", data: lowerLayer },
    { path: "blobs/layer2.tar.gz", data: gzipSync(upperLayer) },
  ]);
  const violations = inspectSavedImageTar(savedTar);
  assert.ok(violations.some((v) => v.kind === "java" && v.path.includes("usr/local/bin/java")));
  assert.ok(violations.some((v) => v.kind === "quint" && v.path.includes("@informalsystems/quint")));

  const dir = mkdtempSync(path.join(tmpdir(), "symmetry-saved-image-test-"));
  try {
    const tarPath = path.join(dir, "saved.tar");
    writeFileSync(tarPath, savedTar);
    assert.deepEqual(inspectSavedImageTarFile(tarPath), violations);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("must-fail: saved image layer scan decodes zstd layers and rejects truncated layers or missing OCI manifests", () => {
  const zstdLayer = zstdCompressSync(buildTar([{ path: "usr/bin/java", data: "ELF java\n" }]));
  const cleanLayer = buildTar([{ path: "app/bin/symmetry_control", data: "#!/bin/sh\n" }]);
  const zstdManifest = JSON.stringify([{ Config: "cfg.json", Layers: ["blobs/clean.tar", "blobs/zstd.tar.zst"] }]);
  const zstdViolations = inspectSavedImageTar(
    buildTar([
      { path: "manifest.json", data: zstdManifest },
      { path: "blobs/clean.tar", data: cleanLayer },
      { path: "blobs/zstd.tar.zst", data: zstdLayer },
    ]),
  );
  assert.ok(zstdViolations.some((v) => v.kind === "java" && v.path.includes("usr/bin/java")));

  const truncatedManifest = JSON.stringify([{ Config: "cfg.json", Layers: ["blobs/clean.tar", "blobs/short.bin"] }]);
  assert.throws(
    () =>
      inspectSavedImageTar(
        buildTar([
          { path: "manifest.json", data: truncatedManifest },
          { path: "blobs/clean.tar", data: cleanLayer },
          { path: "blobs/short.bin", data: new Uint8Array([1, 2, 3, 4]) },
        ]),
      ),
    /truncated or unrecognized/,
  );

  const indexJson = JSON.stringify({
    manifests: [{ digest: "sha256:aaaa" }, { digest: "sha256:bbbb" }],
  });
  const manifestA = JSON.stringify({ layers: [{ digest: "sha256:cccc" }] });
  assert.throws(
    () =>
      inspectSavedImageTar(
        buildTar([
          { path: "index.json", data: indexJson },
          { path: "blobs/sha256/aaaa", data: manifestA },
          { path: "blobs/sha256/cccc", data: cleanLayer },
        ]),
      ),
    /missing referenced OCI manifest sha256:bbbb/,
  );
});

test("must-fail: saved image scan checks OCI layers alongside manifest.json, multi-level symlinks, hardlinks, and mid-stream truncated headers", () => {
  const cleanLayer = buildTar([{ path: "app/bin/symmetry_control", data: "#!/bin/sh\n" }]);
  const hiddenOciLayer = buildTar([{ path: "usr/bin/java", data: "ELF java\n" }]);
  // Mixed Docker manifest.json (clean) + OCI index.json referencing a second platform layer with java
  const mixed = buildTar([
    { path: "manifest.json", data: JSON.stringify([{ Config: "cfg.json", Layers: ["blobs/sha256/clean"] }]) },
    { path: "index.json", data: JSON.stringify({ manifests: [{ digest: "sha256:ocim" }] }) },
    { path: "blobs/sha256/ocim", data: JSON.stringify({ layers: [{ digest: "sha256:dirty" }] }) },
    { path: "blobs/sha256/clean", data: cleanLayer },
    { path: "blobs/sha256/dirty", data: hiddenOciLayer },
  ]);
  assert.ok(inspectSavedImageTar(mixed).some((v) => v.kind === "java" && v.path.includes("usr/bin/java")));

  // Multi-level relative symlink (../../blobs/...) and root-relative hardlink resolving layers
  const linked = buildTar([
    {
      path: "manifest.json",
      data: JSON.stringify([{ Config: "cfg.json", Layers: ["a/b/sym.tar", "c/hard.tar"] }]),
    },
    { path: "blobs/sha256/target", data: hiddenOciLayer },
    { path: "a/b/sym.tar", typeflag: "2", linkname: "../../blobs/sha256/target" },
    { path: "c/hard.tar", typeflag: "1", linkname: "blobs/sha256/target" },
  ]);
  assert.ok(inspectSavedImageTar(linked).some((v) => v.kind === "java" && v.path.includes("usr/bin/java")));

  // Layer truncated partway through a second header (after one valid clean entry)
  const oneEntry = concatBytes(
    tarHeader("app/bin/symmetry_control", 4, "0"),
    new TextEncoder().encode("#!/\n"),
    new Uint8Array(508),
    new Uint8Array(128).fill(0x41),
  );
  assert.throws(() => inspectImageTar(oneEntry), /truncated tar header/);

  // OCI index with BuildKit in-toto provenance attestation manifest alongside clean runnable platform
  const attestIndex = buildTar([
    {
      path: "index.json",
      data: JSON.stringify({
        manifests: [
          { digest: "sha256:runnable" },
          {
            digest: "sha256:attest",
            annotations: { "vnd.docker.reference.type": "attestation-manifest" },
            platform: { architecture: "unknown", os: "unknown" },
          },
        ],
      }),
    },
    { path: "blobs/sha256/runnable", data: JSON.stringify({ layers: [{ digest: "sha256:clean" }] }) },
    { path: "blobs/sha256/clean", data: cleanLayer },
  ]);
  assert.deepEqual(inspectSavedImageTar(attestIndex), []);

  // Contradictory attestation-manifest with a concrete runnable platform fails closed
  const contradictoryAttest = buildTar([
    {
      path: "index.json",
      data: JSON.stringify({
        manifests: [
          { digest: "sha256:runnable" },
          {
            digest: "sha256:bad",
            annotations: { "vnd.docker.reference.type": "attestation-manifest" },
            platform: { architecture: "arm64", os: "linux" },
          },
        ],
      }),
    },
    { path: "blobs/sha256/runnable", data: JSON.stringify({ layers: [{ digest: "sha256:clean" }] }) },
    { path: "blobs/sha256/clean", data: cleanLayer },
  ]);
  assert.throws(() => inspectSavedImageTar(contradictoryAttest), /contradictory OCI attestation-manifest/);

  // Independent in-toto layer skip inside a non-annotated manifest alongside a clean tar layer
  const intotoLayerIndex = buildTar([
    { path: "index.json", data: JSON.stringify({ manifests: [{ digest: "sha256:m1" }] }) },
    {
      path: "blobs/sha256/m1",
      data: JSON.stringify({
        layers: [
          { digest: "sha256:clean" },
          { digest: "sha256:intoto", mediaType: "application/vnd.in-toto+json" },
        ],
      }),
    },
    { path: "blobs/sha256/clean", data: cleanLayer },
    { path: "blobs/sha256/intoto", data: '{"_type":"https://in-toto.io/Statement/v0.1"}\n' },
  ]);
  assert.deepEqual(inspectSavedImageTar(intotoLayerIndex), []);

  // Compressed layer with 512-byte zero header followed by non-zero trailing data fails closed
  const corruptZeroHeader = concatBytes(new Uint8Array(512), new Uint8Array(512).fill(0x55));
  assert.throws(
    () =>
      inspectSavedImageTar(
        buildTar([
          {
            path: "manifest.json",
            data: JSON.stringify([{ Config: "cfg.json", Layers: ["blobs/clean.tar", "blobs/corrupt.tar.gz"] }]),
          },
          { path: "blobs/clean.tar", data: cleanLayer },
          { path: "blobs/corrupt.tar.gz", data: gzipSync(corruptZeroHeader) },
        ]),
      ),
    /non-zero trailing data after empty header/,
  );
});
