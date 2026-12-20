import { closeSync, fstatSync, openSync, readSync } from "node:fs";
import path from "node:path";
import { gunzipSync, zstdDecompressSync } from "node:zlib";

export type ImageToolchainKind = "java" | "quint";

export interface ImageToolchainViolation {
  kind: ImageToolchainKind;
  path: string;
  reason: string;
}

const JAVA_BASENAMES: Record<string, true> = {
  java: true,
  "java.exe": true,
  javac: true,
  "javac.exe": true,
  "libjvm.so": true,
  "libjvm.dylib": true,
};
const JAVA_SEGMENTS: Record<string, true> = { jvm: true, jdk: true, jre: true };
const JAVA_PATTERNS = /(?:^|\/)(?:openjdk|temurin|tla2tools|apalache)[^/]*(?:\/|$)|\.jar$/i;
const QUINT_SEGMENTS: Record<string, true> = {
  quint: true,
  "quint.exe": true,
  "quint.cmd": true,
  "quint.ps1": true,
};
const MANIFEST_BASENAMES: Record<string, true> = {
  "package.json": true,
  "pnpm-lock.yaml": true,
  "yarn.lock": true,
  "package-lock.json": true,
  "bun.lock": true,
  "bun.lockb": true,
};
const AUXILIARY_TYPEFLAGS: Record<string, true> = { L: true, K: true, x: true, g: true };
const QUINT_PACKAGE = "@informalsystems/quint";
const QUINT_PACKAGE_BYTES = new TextEncoder().encode(QUINT_PACKAGE);

interface TarHeader {
  name: string;
  prefix: string;
  linkname: string;
  size: number;
  typeflag: string;
}

interface PendingOverrides {
  path: string | null;
  linkpath: string | null;
  size: number | null;
}

interface TarSource {
  totalBytes: number;
  read(offset: number, length: number): Uint8Array;
}

function normalizePath(raw: string): string {
  return raw.replace(/\\/g, "/").replace(/^\.\//, "").replace(/\/+$/, "");
}

function pathViolations(entryPath: string): ImageToolchainViolation[] {
  const normalized = normalizePath(entryPath);
  if (normalized === "") return [];
  const segments = normalized.split("/").filter((segment) => segment.length > 0);
  const basename = (segments.at(-1) ?? "").toLowerCase();
  const lowerPath = normalized.toLowerCase();
  const violations: ImageToolchainViolation[] = [];

  if (Object.hasOwn(JAVA_BASENAMES, basename)) {
    violations.push({ kind: "java", path: normalized, reason: `java artifact ${basename}` });
  } else if (segments.some((segment) => Object.hasOwn(JAVA_SEGMENTS, segment.toLowerCase()))) {
    violations.push({ kind: "java", path: normalized, reason: "JVM/JDK/JRE path segment" });
  } else if (JAVA_PATTERNS.test(lowerPath)) {
    violations.push({ kind: "java", path: normalized, reason: `JVM/TLC artifact ${basename}` });
  }

  if (lowerPath.includes(QUINT_PACKAGE)) {
    violations.push({ kind: "quint", path: normalized, reason: `Quint package ${QUINT_PACKAGE}` });
  } else if (segments.some((segment) => Object.hasOwn(QUINT_SEGMENTS, segment.toLowerCase()))) {
    violations.push({ kind: "quint", path: normalized, reason: `Quint artifact ${basename}` });
  }
  return violations;
}

function mentionsQuintPackage(data: Uint8Array): boolean {
  const needle = QUINT_PACKAGE_BYTES;
  const lastStart = data.byteLength - needle.byteLength;
  for (let start = data.indexOf(0x40); start >= 0 && start <= lastStart; start = data.indexOf(0x40, start + 1)) {
    let matches = true;
    for (let index = 1; index < needle.byteLength; index += 1) {
      const byte = data[start + index] ?? 0;
      const lowered = byte >= 0x41 && byte <= 0x5a ? byte + 0x20 : byte;
      if (lowered !== needle[index]) {
        matches = false;
        break;
      }
    }
    if (matches) return true;
  }
  return false;
}

function isManifestPath(entryPath: string): boolean {
  const normalized = normalizePath(entryPath);
  const basename = (normalized.split("/").at(-1) ?? "").toLowerCase();
  return Object.hasOwn(MANIFEST_BASENAMES, basename);
}

function manifestViolations(entryPath: string, data: Uint8Array): ImageToolchainViolation[] {
  if (!isManifestPath(entryPath) || !mentionsQuintPackage(data)) return [];
  return [{ kind: "quint", path: normalizePath(entryPath), reason: `manifest references ${QUINT_PACKAGE}` }];
}

function cString(header: Uint8Array, offset: number, length: number): string {
  const slice = header.subarray(offset, offset + length);
  const end = slice.indexOf(0);
  const bytes = end >= 0 ? slice.subarray(0, end) : slice;
  return new TextDecoder().decode(bytes);
}

function parseOctal(header: Uint8Array, offset: number, length: number): number {
  const raw = cString(header, offset, length).trim();
  if (raw === "") return 0;
  if (!/^[0-7]+$/.test(raw)) throw new Error(`invalid tar octal field ${JSON.stringify(raw)}`);
  return Number.parseInt(raw, 8);
}

function parseSize(header: Uint8Array, offset: number, length: number): number {
  const first = header[offset] ?? 0;
  if ((first & 0x80) !== 0) {
    if ((first & 0x40) !== 0) throw new Error("negative tar base-256 size");
    let value = first & 0x7f;
    for (let index = 1; index < length; index += 1) {
      value = value * 256 + (header[offset + index] ?? 0);
      if (!Number.isSafeInteger(value)) throw new Error("tar base-256 size exceeds safe integer range");
    }
    return value;
  }
  return parseOctal(header, offset, length);
}

function isZeroBlock(block: Uint8Array): boolean {
  for (const byte of block) {
    if (byte !== 0) return false;
  }
  return true;
}

function parsePax(data: Uint8Array): PendingOverrides {
  const decoder = new TextDecoder();
  const parsed: PendingOverrides = { path: null, linkpath: null, size: null };
  let offset = 0;
  while (offset < data.byteLength) {
    const space = data.indexOf(0x20, offset);
    if (space < 0) throw new Error("malformed PAX record: missing length delimiter");
    const lengthText = decoder.decode(data.subarray(offset, space));
    if (!/^[0-9]+$/.test(lengthText)) throw new Error(`malformed PAX record length ${JSON.stringify(lengthText)}`);
    const length = Number.parseInt(lengthText, 10);
    if (!Number.isSafeInteger(length) || length <= 0) throw new Error(`invalid PAX record length ${lengthText}`);
    const recordEnd = offset + length;
    if (recordEnd > data.byteLength || recordEnd <= space + 1 || data[recordEnd - 1] !== 0x0a) {
      throw new Error("malformed or truncated PAX record");
    }
    const record = data.subarray(space + 1, recordEnd - 1);
    const equals = record.indexOf(0x3d);
    if (equals < 0) throw new Error("malformed PAX record: missing '='");
    const key = decoder.decode(record.subarray(0, equals));
    const value = record.subarray(equals + 1);
    if (key === "path") parsed.path = decoder.decode(value);
    else if (key === "linkpath") parsed.linkpath = decoder.decode(value);
    else if (key === "size") {
      const raw = decoder.decode(value);
      if (!/^[0-9]+$/.test(raw)) throw new Error(`invalid PAX size ${JSON.stringify(raw)}`);
      const size = Number.parseInt(raw, 10);
      if (!Number.isSafeInteger(size)) throw new Error(`PAX size ${raw} exceeds safe integer range`);
      parsed.size = size;
    }
    offset = recordEnd;
  }
  return parsed;
}

function parseHeader(header: Uint8Array): TarHeader {
  return {
    name: cString(header, 0, 100),
    prefix: cString(header, 345, 155),
    linkname: cString(header, 157, 100),
    size: parseSize(header, 124, 12),
    typeflag: String.fromCharCode(header[156] ?? 0),
  };
}

function readData(source: TarSource, offset: number, size: number): Uint8Array {
  if (size === 0) return new Uint8Array(0);
  if (offset < 0 || offset + size > source.totalBytes) throw new Error("truncated tar entry");
  return source.read(offset, size);
}

function inspectTarSource(source: TarSource, options?: { prefix?: string; allowEmpty?: boolean }): ImageToolchainViolation[] {
  const found = new Map<string, ImageToolchainViolation>();
  const prefix = options?.prefix ?? "";
  const record = (violation: ImageToolchainViolation): void => {
    const scopedPath = prefix !== "" ? `${prefix}:${violation.path}` : violation.path;
    const key = `${violation.kind}:${scopedPath}`;
    if (!found.has(key)) found.set(key, { ...violation, path: scopedPath });
  };
  const recordPath = (entryPath: string): void => {
    for (const violation of pathViolations(entryPath)) record(violation);
  };
  let offset = 0;
  let entries = 0;
  let pending: PendingOverrides = { path: null, linkpath: null, size: null };
  let globalPax: PendingOverrides = { path: null, linkpath: null, size: null };
  while (offset + 512 <= source.totalBytes) {
    const headerBytes = source.read(offset, 512);
    if (isZeroBlock(headerBytes)) break;
    const header = parseHeader(headerBytes);
    const auxiliary = Object.hasOwn(AUXILIARY_TYPEFLAGS, header.typeflag);
    const size = auxiliary ? header.size : (pending.size ?? globalPax.size ?? header.size);
    const dataStart = offset + 512;
    const dataEnd = dataStart + size;
    if (dataEnd > source.totalBytes) throw new Error("truncated tar entry");
    const headerPath = header.prefix.length > 0 ? `${header.prefix}/${header.name}` : header.name;
    const entryPath = pending.path ?? globalPax.path ?? headerPath;
    const linkTarget = pending.linkpath ?? globalPax.linkpath ?? header.linkname;
    if (header.typeflag === "L") {
      pending = { ...pending, path: new TextDecoder().decode(readData(source, dataStart, size)).replace(/\0+$/, "") };
    } else if (header.typeflag === "K") {
      pending = { ...pending, linkpath: new TextDecoder().decode(readData(source, dataStart, size)).replace(/\0+$/, "") };
    } else if (header.typeflag === "x") {
      const pax = parsePax(readData(source, dataStart, size));
      pending = { path: pax.path ?? pending.path, linkpath: pax.linkpath ?? pending.linkpath, size: pax.size ?? pending.size };
    } else if (header.typeflag === "g") {
      const pax = parsePax(readData(source, dataStart, size));
      globalPax = { path: pax.path ?? globalPax.path, linkpath: pax.linkpath ?? globalPax.linkpath, size: pax.size ?? globalPax.size };
    } else {
      pending = { path: null, linkpath: null, size: null };
      entries += 1;
      recordPath(entryPath);
      if ((header.typeflag === "1" || header.typeflag === "2") && linkTarget !== "") recordPath(linkTarget);
      if ((header.typeflag === "0" || header.typeflag === "\0" || header.typeflag === "7") && isManifestPath(entryPath)) {
        for (const violation of manifestViolations(entryPath, readData(source, dataStart, size))) record(violation);
      }
    }
    offset = dataStart + Math.ceil(size / 512) * 512;
  }
  if (offset < source.totalBytes && offset + 512 > source.totalBytes) {
    throw new Error("truncated tar header");
  }
  if (entries === 0 && !options?.allowEmpty) {
    throw new Error("empty tar archive: expected at least one filesystem entry");
  }
  return [...found.values()].sort((left, right) =>
    left.kind.localeCompare(right.kind) || left.path.localeCompare(right.path),
  );
}

function inspectSavedImageSource(source: TarSource): ImageToolchainViolation[] {
  const found = new Map<string, ImageToolchainViolation>();
  const record = (violation: ImageToolchainViolation): void => {
    const key = `${violation.kind}:${violation.path}`;
    if (!found.has(key)) found.set(key, violation);
  };
  let offset = 0;
  let pending: PendingOverrides = { path: null, linkpath: null, size: null };
  let globalPax: PendingOverrides = { path: null, linkpath: null, size: null };
  const layerLocations = new Map<string, { dataStart: number; size: number }>();
  const entryLinks = new Map<string, string>();
  let manifestBytes: Uint8Array | null = null;
  let ociIndexBytes: Uint8Array | null = null;

  while (offset + 512 <= source.totalBytes) {
    const headerBytes = source.read(offset, 512);
    if (isZeroBlock(headerBytes)) break;
    const header = parseHeader(headerBytes);
    const auxiliary = Object.hasOwn(AUXILIARY_TYPEFLAGS, header.typeflag);
    const size = auxiliary ? header.size : (pending.size ?? globalPax.size ?? header.size);
    const dataStart = offset + 512;
    const dataEnd = dataStart + size;
    if (dataEnd > source.totalBytes) throw new Error("truncated tar entry");
    const headerPath = header.prefix.length > 0 ? `${header.prefix}/${header.name}` : header.name;
    const entryPath = normalizePath(pending.path ?? globalPax.path ?? headerPath);
    const linkTarget = normalizePath(pending.linkpath ?? globalPax.linkpath ?? header.linkname);
    if (header.typeflag === "L") {
      pending = { ...pending, path: new TextDecoder().decode(readData(source, dataStart, size)).replace(/\0+$/, "") };
    } else if (header.typeflag === "K") {
      pending = { ...pending, linkpath: new TextDecoder().decode(readData(source, dataStart, size)).replace(/\0+$/, "") };
    } else if (header.typeflag === "x") {
      const pax = parsePax(readData(source, dataStart, size));
      pending = { path: pax.path ?? pending.path, linkpath: pax.linkpath ?? pending.linkpath, size: pax.size ?? pending.size };
    } else if (header.typeflag === "g") {
      const pax = parsePax(readData(source, dataStart, size));
      globalPax = { path: pax.path ?? globalPax.path, linkpath: pax.linkpath ?? globalPax.linkpath, size: pax.size ?? globalPax.size };
    } else {
      pending = { path: null, linkpath: null, size: null };
      if (header.typeflag === "0" || header.typeflag === "\0" || header.typeflag === "7") {
        if (entryPath === "manifest.json") {
          manifestBytes = readData(source, dataStart, size);
        } else if (entryPath === "index.json") {
          ociIndexBytes = readData(source, dataStart, size);
        }
        layerLocations.set(entryPath, { dataStart, size });
      } else if ((header.typeflag === "1" || header.typeflag === "2") && linkTarget !== "") {
        const dir = entryPath.includes("/") ? entryPath.slice(0, entryPath.lastIndexOf("/")) : "";
        const joined =
          header.typeflag === "2" && !linkTarget.startsWith("/") && dir !== ""
            ? path.posix.normalize(`${dir}/${linkTarget}`)
            : path.posix.normalize(linkTarget);
        const resolved = normalizePath(joined).replace(/^\/+/, "");
        entryLinks.set(entryPath, resolved);
      }
    }
    offset = dataStart + Math.ceil(size / 512) * 512;
  }
  if (offset < source.totalBytes && offset + 512 > source.totalBytes) {
    throw new Error("truncated outer tar header");
  }

  const resolveLocation = (targetPath: string): { dataStart: number; size: number } | undefined => {
    let current = normalizePath(targetPath);
    const visited = new Set<string>();
    while (!layerLocations.has(current) && entryLinks.has(current) && !visited.has(current)) {
      visited.add(current);
      current = entryLinks.get(current) ?? current;
    }
    return layerLocations.get(current);
  };

  const layerPaths: string[] = [];
  if (manifestBytes !== null) {
    const parsed = JSON.parse(new TextDecoder().decode(manifestBytes)) as Array<{ Layers?: unknown }>;
    if (Array.isArray(parsed)) {
      for (const item of parsed) {
        if (item && Array.isArray(item.Layers)) {
          for (const layer of item.Layers) {
            if (typeof layer === "string") layerPaths.push(normalizePath(layer));
          }
        }
      }
    }
  }
  if (ociIndexBytes !== null) {
    const index = JSON.parse(new TextDecoder().decode(ociIndexBytes)) as {
      manifests?: Array<{
        digest?: string;
        annotations?: Record<string, unknown>;
        platform?: { architecture?: string; os?: string };
      }>;
    };
    const seenDigests = new Set<string>();
    const isAttestationDescriptor = (desc: {
      annotations?: Record<string, unknown>;
      platform?: { architecture?: string; os?: string };
    } | undefined): boolean => {
      if (desc?.annotations?.["vnd.docker.reference.type"] !== "attestation-manifest") return false;
      const arch = desc.platform?.architecture;
      const os = desc.platform?.os;
      if (arch === "unknown" && os === "unknown") return true;
      throw new Error(
        `contradictory OCI attestation-manifest descriptor with runnable platform ${String(os)}/${String(arch)}`,
      );
    };
    const visitManifest = (digest: string): void => {
      if (seenDigests.has(digest)) return;
      seenDigests.add(digest);
      const [algo, hex] = digest.split(":");
      const blobPath = algo && hex ? `blobs/${algo}/${hex}` : "";
      const loc = blobPath !== "" ? resolveLocation(blobPath) : undefined;
      if (!loc) throw new Error(`saved image archive missing referenced OCI manifest ${digest}`);
      const doc = JSON.parse(new TextDecoder().decode(readData(source, loc.dataStart, loc.size))) as {
        manifests?: Array<{
          digest?: string;
          annotations?: Record<string, unknown>;
          platform?: { architecture?: string; os?: string };
        }>;
        layers?: Array<{ digest?: string; mediaType?: string }>;
      };
      if (Array.isArray(doc.manifests)) {
        for (const child of doc.manifests) {
          if (isAttestationDescriptor(child)) continue;
          if (typeof child?.digest === "string") visitManifest(child.digest);
        }
      }
      if (Array.isArray(doc.layers)) {
        for (const layer of doc.layers) {
          if (typeof layer?.mediaType === "string" && layer.mediaType.startsWith("application/vnd.in-toto+json")) {
            continue;
          }
          if (typeof layer?.digest === "string") {
            const [lAlgo, lHex] = layer.digest.split(":");
            if (lAlgo && lHex) layerPaths.push(`blobs/${lAlgo}/${lHex}`);
          }
        }
      }
    };
    for (const entry of index.manifests ?? []) {
      if (isAttestationDescriptor(entry)) continue;
      if (typeof entry?.digest === "string") visitManifest(entry.digest);
    }
  }

  if (layerPaths.length === 0) {
    throw new Error("saved image archive contains no inspectable layers");
  }

  const inspectBufferLayer = (layerPath: string, raw: Uint8Array): void => {
    if (raw.byteLength === 0) return;
    if (raw.byteLength < 512) {
      throw new Error(`saved image layer ${layerPath} is truncated (${raw.byteLength} bytes)`);
    }
    if (isZeroBlock(raw.subarray(0, 512))) {
      for (let pos = 512; pos < raw.byteLength; pos += 512) {
        if (!isZeroBlock(raw.subarray(pos, Math.min(pos + 512, raw.byteLength)))) {
          throw new Error(`saved image layer ${layerPath} has non-zero trailing data after empty header`);
        }
      }
      return;
    }
    for (const v of inspectTarSource(
      {
        totalBytes: raw.byteLength,
        read(off: number, len: number): Uint8Array {
          if (off < 0 || len < 0 || off + len > raw.byteLength) throw new Error("truncated tar entry");
          return raw.subarray(off, off + len);
        },
      },
      { prefix: `layer(${layerPath})`, allowEmpty: true },
    )) {
      record(v);
    }
  };

  let inspectedLayers = 0;
  for (const layerPath of new Set(layerPaths)) {
    const loc = resolveLocation(layerPath);
    if (!loc) throw new Error(`saved image archive missing referenced layer ${layerPath}`);
    if (loc.size === 0) continue;
    const probe = source.read(loc.dataStart, Math.min(512, loc.size));
    if (probe.byteLength >= 2 && probe[0] === 0x1f && probe[1] === 0x8b) {
      const raw = gunzipSync(readData(source, loc.dataStart, loc.size));
      inspectBufferLayer(layerPath, raw);
      if (raw.byteLength >= 512 && !isZeroBlock(raw.subarray(0, 512))) inspectedLayers += 1;
    } else if (
      probe.byteLength >= 4 &&
      probe[0] === 0x28 &&
      probe[1] === 0xb5 &&
      probe[2] === 0x2f &&
      probe[3] === 0xfd
    ) {
      const raw = new Uint8Array(zstdDecompressSync(readData(source, loc.dataStart, loc.size)));
      inspectBufferLayer(layerPath, raw);
      if (raw.byteLength >= 512 && !isZeroBlock(raw.subarray(0, 512))) inspectedLayers += 1;
    } else if (probe.byteLength < 512) {
      throw new Error(`saved image layer ${layerPath} is truncated or unrecognized (${loc.size} bytes)`);
    } else if (isZeroBlock(probe)) {
      // Standard empty tar layer (zero blocks only); verify every remaining 512-byte block is zero.
      for (let pos = 512; pos < loc.size; pos += 512) {
        const chunk = source.read(loc.dataStart + pos, Math.min(512, loc.size - pos));
        if (!isZeroBlock(chunk)) {
          throw new Error(`saved image layer ${layerPath} has non-zero trailing data after empty header`);
        }
      }
    } else {
      inspectedLayers += 1;
      for (const v of inspectTarSource(
        {
          totalBytes: loc.size,
          read(off: number, len: number): Uint8Array {
            if (off < 0 || len < 0 || off + len > loc.size) throw new Error("truncated tar entry");
            return source.read(loc.dataStart + off, len);
          },
        },
        { prefix: `layer(${layerPath})`, allowEmpty: true },
      )) {
        record(v);
      }
    }
  }

  if (inspectedLayers === 0) {
    throw new Error("saved image archive had zero non-empty tar layers");
  }

  return [...found.values()].sort((left, right) =>
    left.kind.localeCompare(right.kind) || left.path.localeCompare(right.path),
  );
}

/**
 * Inspect a flattened container root filesystem tar (as produced by `docker export`) for
 * any Java/JVM binary or Quint package/binary, following symlink and hardlink targets.
 * Parsing the tar directly avoids executing a shell in the image, so scratch and distroless
 * images are inspected the same way.
 */
export function inspectImageTar(tar: Uint8Array): ImageToolchainViolation[] {
  return inspectTarSource({
    totalBytes: tar.byteLength,
    read(offset: number, length: number): Uint8Array {
      if (offset < 0 || length < 0 || offset + length > tar.byteLength) throw new Error("truncated tar entry");
      return tar.subarray(offset, offset + length);
    },
  });
}

/**
 * Streaming variant of `inspectImageTar`: reads only 512-byte headers and the small set of
 * payloads (manifests, PAX records, GNU long names/links) needed for inspection, seeking
 * past every other file so multi-hundred-MB root filesystems never load into memory.
 */
export function inspectImageTarFile(tarPath: string): ImageToolchainViolation[] {
  const fd = openSync(tarPath, "r");
  try {
    const totalBytes = fstatSync(fd).size;
    return inspectTarSource({
      totalBytes,
      read(offset: number, length: number): Uint8Array {
        const buffer = Buffer.allocUnsafe(length);
        let read = 0;
        while (read < length) {
          const count = readSync(fd, buffer, read, length - read, offset + read);
          if (count <= 0) throw new Error("truncated tar entry");
          read += count;
        }
        return buffer;
      },
    });
  } finally {
    closeSync(fd);
  }
}

/**
 * Inspect every layer of a `docker save` / OCI image archive so a forbidden toolchain
 * copied into an earlier final-stage layer and deleted in a later layer is still caught.
 */
export function inspectSavedImageTar(tar: Uint8Array): ImageToolchainViolation[] {
  return inspectSavedImageSource({
    totalBytes: tar.byteLength,
    read(offset: number, length: number): Uint8Array {
      if (offset < 0 || length < 0 || offset + length > tar.byteLength) throw new Error("truncated tar entry");
      return tar.subarray(offset, offset + length);
    },
  });
}

export function inspectSavedImageTarFile(tarPath: string): ImageToolchainViolation[] {
  const fd = openSync(tarPath, "r");
  try {
    const totalBytes = fstatSync(fd).size;
    return inspectSavedImageSource({
      totalBytes,
      read(offset: number, length: number): Uint8Array {
        const buffer = Buffer.allocUnsafe(length);
        let read = 0;
        while (read < length) {
          const count = readSync(fd, buffer, read, length - read, offset + read);
          if (count <= 0) throw new Error("truncated tar entry");
          read += count;
        }
        return buffer;
      },
    });
  } finally {
    closeSync(fd);
  }
}
