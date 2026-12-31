import assert from "node:assert/strict";
import { writeFileSync } from "node:fs";
import path from "node:path";
import { gzipSync, zstdCompressSync } from "node:zlib";
import { test } from "bun:test";
import { inspectImageTar, inspectImageTarFile, inspectSavedImageTar, inspectSavedImageTarFile } from "../lib/image-scan.ts";
import { tempDirs } from "./support.ts";

const tempDir = tempDirs();
const encoder = new TextEncoder();

interface Entry {
  path: string;
  data?: string | Uint8Array;
  type?: string;
  link?: string;
  /** Size written in the header, when it must differ from the data length. */
  headerSize?: number;
  base256?: boolean;
}

function header(entry: Entry, size: number): Uint8Array {
  const block = new Uint8Array(512);
  const put = (text: string, offset: number) => block.set(encoder.encode(text).subarray(0, 100), offset);
  put(entry.path, 0);
  if (entry.base256) {
    block[124] = 0x80;
    for (let index = 135, rest = size; index > 124; index -= 1, rest = Math.floor(rest / 256)) block[index] = rest % 256;
  } else {
    put(`${size.toString(8).padStart(11, "0")}\0`, 124);
  }
  block[156] = (entry.type ?? (entry.data === undefined ? "5" : "0")).charCodeAt(0);
  put(entry.link ?? "", 157);
  put("ustar\0", 257);
  return block;
}

const padded = (data: Uint8Array): Uint8Array => Buffer.concat([data, new Uint8Array((512 - (data.length % 512)) % 512)]);

function tar(...entries: Entry[]): Uint8Array {
  const blocks = entries.flatMap((entry) => {
    const data = typeof entry.data === "string" ? encoder.encode(entry.data) : (entry.data ?? new Uint8Array());
    return [header(entry, entry.headerSize ?? data.length), padded(data)];
  });
  return Buffer.concat([...blocks, new Uint8Array(1024)]);
}

/** A PAX record: its decimal byte length counts itself. */
function pax(key: string, value: string): Uint8Array {
  const body = encoder.encode(` ${key}=${value}\n`);
  let length = body.length + 1;
  while (String(length).length + body.length !== length) length = String(length).length + body.length;
  return Buffer.concat([encoder.encode(String(length)), body]);
}

const found = (violations: Array<{ kind: string; path: string }>): string[] => violations.map((violation) => `${violation.kind} ${violation.path}`);
const manifest = '{"dependencies":{"@InformalSystems/Quint":"0.35.0"}}';
const java = { path: "opt/x/bin/java", data: "elf" };

test("a runtime filesystem without Java or Quint is clean", () => {
  assert.deepEqual(
    inspectImageTar(tar(
      { path: "app/bin/symmetry_control", data: "#!/bin/sh" },
      { path: "usr/lib/erlang/bin/beam.smp", data: "elf" },
      { path: "app/package.json", data: '{"name":"javascript-quintet"}' },
    )),
    [],
  );
});

test("Java artifacts and Quint binaries, packages and manifest references are flagged", () => {
  for (const [file, kind] of [
    ["usr/bin/javac", "java"],
    ["usr/lib/libjvm.so", "java"],
    ["usr/lib/jvm/x", "java"],
    ["opt/temurin-25/release", "java"],
    ["opt/lib/tla2tools-1.8.jar", "java"],
    ["srv/app.JAR", "java"],
    ["usr/local/bin/quint", "quint"],
    ["app/node_modules/@informalsystems/quint/cli.ts", "quint"],
  ] as const) {
    assert.deepEqual(found(inspectImageTar(tar({ path: file, data: "x" }))), [`${kind} ${file}`]);
  }
  // Manifests are read whole, however large.
  const large = `${" ".repeat(2_100_000)}${manifest}`;
  assert.deepEqual(found(inspectImageTar(tar({ path: "app/bun.lock", data: large }))), ["quint app/bun.lock"]);
});

test("long names, PAX records, base-256 sizes and link targets are honoured, in memory and from a file", () => {
  const long = `${"d/".repeat(60)}bin/java`;
  const archives: Array<[string, Uint8Array, string[]]> = [
    ["GNU long name", tar({ path: "././@LongLink", type: "L", data: `${long}\0` }, { path: "short", data: "x" }), [`java ${long}`]],
    ["GNU long link", tar({ path: "././@LongLink", type: "K", data: `${long}\0` }, { path: "l", type: "2", link: "short" }), [`java ${long}`]],
    ["PAX path in bytes", tar({ path: "p", type: "x", data: pax("path", "é/bin/java") }, { path: "short", data: "x" }), ["java é/bin/java"]],
    ["PAX linkpath", tar({ path: "p", type: "x", data: pax("linkpath", "/usr/bin/quint") }, { path: "l", type: "1", link: "y" }), ["quint /usr/bin/quint"]],
    ["global PAX path", tar({ path: "g", type: "g", data: pax("path", "bin/java") }, { path: "short", data: "x" }), ["java bin/java"]],
    [
      "PAX size",
      tar({ path: "p", type: "x", data: pax("size", String(manifest.length)) }, { path: "package.json", data: manifest, headerSize: 0 }, java),
      [`java ${java.path}`, "quint package.json"],
    ],
    ["base-256 size", tar({ path: "package.json", data: manifest, base256: true }, java), [`java ${java.path}`, "quint package.json"]],
    ["symlink target", tar({ path: "usr/bin/run", type: "2", link: "../lib/jvm/run" }), ["java ../lib/jvm/run"]],
  ];
  const file = path.join(tempDir(), "image.tar");
  for (const [label, bytes, expected] of archives) {
    assert.deepEqual(found(inspectImageTar(bytes)), expected, label);
    writeFileSync(file, bytes);
    assert.deepEqual(found(inspectImageTarFile(file)), expected, `${label} (file)`);
  }
});

const blob = (name: string, data: Uint8Array | string): Entry => ({ path: `blobs/sha256/${name}`, data });
const layerOf = (file: string): Uint8Array => tar({ path: file, data: "x" });
const index = (...manifests: unknown[]): Entry => ({ path: "index.json", data: JSON.stringify({ manifests }) });
const attestation = (platform: object) => ({ digest: "sha256:att", annotations: { "vnd.docker.reference.type": "attestation-manifest" }, platform });

test("every layer of a saved image is scanned, whatever lists, compresses or later deletes it", () => {
  const image = tar(
    { path: "manifest.json", data: JSON.stringify([{ Layers: ["legacy/layer.tar", "gz", "linked.tar"] }]) },
    { path: "legacy/layer.tar", data: layerOf("a/bin/java") },
    { path: "gz", data: gzipSync(layerOf("b/bin/java")) },
    blob("real", layerOf("c/bin/java")),
    { path: "linked.tar", type: "2", link: "blobs/sha256/real" },
    index({ digest: "sha256:list" }, attestation({ architecture: "unknown", os: "unknown" })),
    blob("list", JSON.stringify({ manifests: [{ digest: "sha256:image" }] })),
    blob("image", JSON.stringify({
      layers: [
        { digest: "sha256:zstd" },
        { digest: "sha256:whiteout" },
        { digest: "sha256:empty" },
        { digest: "sha256:statement", mediaType: "application/vnd.in-toto+json" },
      ],
    })),
    blob("zstd", zstdCompressSync(layerOf("d/bin/java"))),
    blob("whiteout", layerOf("d/bin/.wh.java")),
    blob("empty", new Uint8Array(1024)),
  );
  const expected = [
    "java layer(blobs/sha256/zstd):d/bin/java",
    "java layer(gz):b/bin/java",
    "java layer(legacy/layer.tar):a/bin/java",
    "java layer(linked.tar):c/bin/java",
  ];
  assert.deepEqual(found(inspectSavedImageTar(image)), expected);
  const file = path.join(tempDir(), "saved.tar");
  writeFileSync(file, image);
  assert.deepEqual(found(inspectSavedImageTarFile(file)), expected);
});

test("anything that cannot be inspected fails the scan", () => {
  const legacy = (layer: Uint8Array | string) => tar({ path: "manifest.json", data: '[{"Layers":["l"]}]' }, { path: "l", data: layer });
  const trailing = Buffer.concat([new Uint8Array(512), Buffer.from("x".repeat(512))]);
  const rootfs: Array<[Uint8Array, RegExp]> = [
    [new Uint8Array(0), /empty tar archive/],
    [new Uint8Array(1024), /empty tar archive/],
    [tar(java).subarray(0, 512), /truncated tar entry/],
    [Buffer.concat([header({ path: "a", data: "" }, 0), new Uint8Array(100).fill(1)]), /truncated tar header/],
    [tar({ path: "p", type: "x", data: "9 nonsense" }, java), /PAX record/],
  ];
  for (const [bytes, problem] of rootfs) assert.throws(() => inspectImageTar(bytes), problem);
  const saved: Array<[Uint8Array, RegExp]> = [
    [tar({ path: "other", data: "x" }), /no inspectable layers/],
    [tar({ path: "manifest.json", data: '[{"Layers":["absent"]}]' }), /missing referenced layer absent/],
    [legacy("not a tar"), /truncated or unrecognized/],
    [legacy(gzipSync("short")), /is truncated/],
    [legacy(trailing), /non-zero trailing data/],
    [legacy(gzipSync(trailing)), /non-zero trailing data/],
    [legacy(new Uint8Array(1024)), /zero non-empty tar layers/],
    [tar(index({ digest: "sha256:absent" })), /missing referenced OCI manifest sha256:absent/],
    [tar(index(attestation({ architecture: "amd64", os: "linux" }))), /contradictory OCI attestation-manifest/],
  ];
  for (const [bytes, problem] of saved) assert.throws(() => inspectSavedImageTar(bytes), problem, String(problem));
});
