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
const QUINT_PACKAGE = "@informalsystems/quint";
const QUINT_PACKAGE_BYTES = new TextEncoder().encode(QUINT_PACKAGE);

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

function manifestViolations(entryPath: string, data: Uint8Array): ImageToolchainViolation[] {
  const normalized = normalizePath(entryPath);
  const basename = (normalized.split("/").at(-1) ?? "").toLowerCase();
  if (!Object.hasOwn(MANIFEST_BASENAMES, basename) || !mentionsQuintPackage(data)) return [];
  return [{ kind: "quint", path: normalized, reason: `manifest references ${QUINT_PACKAGE}` }];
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

function isZeroBlock(block: Uint8Array): boolean {
  for (const byte of block) {
    if (byte !== 0) return false;
  }
  return true;
}

function parsePaxPath(data: Uint8Array): string | null {
  const decoder = new TextDecoder();
  let offset = 0;
  let path: string | null = null;
  while (offset < data.byteLength) {
    const space = data.indexOf(0x20, offset);
    if (space < 0) break;
    const length = Number.parseInt(decoder.decode(data.subarray(offset, space)), 10);
    if (!Number.isFinite(length) || length <= 0) break;
    const recordEnd = offset + length;
    if (recordEnd > data.byteLength || recordEnd <= space + 1 || data[recordEnd - 1] !== 0x0a) break;
    const record = data.subarray(space + 1, recordEnd - 1);
    const equals = record.indexOf(0x3d);
    if (equals >= 0 && decoder.decode(record.subarray(0, equals)) === "path") {
      path = decoder.decode(record.subarray(equals + 1));
    }
    offset = recordEnd;
  }
  return path;
}

/**
 * Inspect a flattened container root filesystem tar (as produced by `docker export`) for
 * any Java/JVM binary or Quint package/binary. Parsing the tar directly avoids executing a
 * shell in the image, so scratch and distroless images are inspected the same way.
 */
export function inspectImageTar(tar: Uint8Array): ImageToolchainViolation[] {
  const found = new Map<string, ImageToolchainViolation>();
  const record = (violation: ImageToolchainViolation): void => {
    const key = `${violation.kind}:${violation.path}`;
    if (!found.has(key)) found.set(key, violation);
  };
  let offset = 0;
  let overridePath: string | null = null;
  while (offset + 512 <= tar.byteLength) {
    const header = tar.subarray(offset, offset + 512);
    if (isZeroBlock(header)) break;
    const name = cString(header, 0, 100);
    const prefix = cString(header, 345, 155);
    const size = parseOctal(header, 124, 12);
    const typeflag = String.fromCharCode(header[156] ?? 0);
    const headerPath = prefix.length > 0 ? `${prefix}/${name}` : name;
    const dataStart = offset + 512;
    const dataEnd = dataStart + size;
    if (dataEnd > tar.byteLength) throw new Error("truncated tar entry");

    if (typeflag === "L") {
      overridePath = new TextDecoder().decode(tar.subarray(dataStart, dataEnd)).replace(/\0+$/, "");
    } else if (typeflag === "x") {
      overridePath = parsePaxPath(tar.subarray(dataStart, dataEnd));
    } else if (typeflag !== "g") {
      const entryPath = overridePath ?? headerPath;
      overridePath = null;
      if (typeflag === "0" || typeflag === "\0" || typeflag === "7") {
        for (const violation of manifestViolations(entryPath, tar.subarray(dataStart, dataEnd))) {
          record(violation);
        }
      }
      for (const violation of pathViolations(entryPath)) record(violation);
    }
    offset = dataStart + Math.ceil(size / 512) * 512;
  }
  return [...found.values()].sort((left, right) =>
    left.kind.localeCompare(right.kind) || left.path.localeCompare(right.path),
  );
}
