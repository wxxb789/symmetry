import { chmodSync, existsSync, mkdirSync, appendFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { assertOk, runProcess } from "../../.harness/lib/process.ts";

// SHA-256 values from the official gitleaks v8.30.1 release checksums asset.
// https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1
const VERSION = "8.30.1";
const CHECKSUMS: Record<string, { archive: string; sha256: string }> = {
  x64: {
    archive: `gitleaks_${VERSION}_linux_x64.tar.gz`,
    sha256: "551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb",
  },
  arm64: {
    archive: `gitleaks_${VERSION}_linux_arm64.tar.gz`,
    sha256: "e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080",
  },
};

if (process.platform !== "linux") {
  throw new Error(`install-gitleaks supports Linux runners only (got ${process.platform})`);
}
const target = CHECKSUMS[process.arch];
if (!target) {
  throw new Error(`unsupported Linux architecture for gitleaks: ${process.arch}`);
}

const runnerTemp = process.env.RUNNER_TEMP;
if (!runnerTemp) throw new Error("RUNNER_TEMP is required");
const githubPath = process.env.GITHUB_PATH;
if (!githubPath) throw new Error("GITHUB_PATH is required");

const destination = path.join(runnerTemp, `symmetry-gitleaks-${VERSION}`);
mkdirSync(destination, { recursive: true });
const binary = path.join(destination, "gitleaks");

const currentVersion = async (): Promise<string> => {
  if (!existsSync(binary)) return "";
  const probe = await runProcess(binary, ["version"], { timeoutMs: 60_000 });
  return probe.code === 0 ? probe.stdout.trim() : "";
};

if ((await currentVersion()) !== VERSION) {
  const url = `https://github.com/gitleaks/gitleaks/releases/download/v${VERSION}/${target.archive}`;
  const response = await fetch(url);
  if (!response.ok) throw new Error(`failed to download ${url}: HTTP ${response.status}`);
  const bytes = new Uint8Array(await response.arrayBuffer());
  const actual = new Bun.CryptoHasher("sha256").update(bytes).digest("hex");
  if (actual !== target.sha256) {
    throw new Error(`gitleaks checksum mismatch: got ${actual}, want ${target.sha256}`);
  }
  const archivePath = path.join(destination, target.archive);
  writeFileSync(archivePath, bytes);
  assertOk(
    await runProcess("tar", ["--extract", "--gzip", "--file", archivePath, "--directory", destination, "gitleaks"], { timeoutMs: 120_000 }),
    "failed to extract gitleaks",
  );
  chmodSync(binary, 0o755);
}

if ((await currentVersion()) !== VERSION) {
  throw new Error(`gitleaks version check failed (want ${VERSION})`);
}

appendFileSync(githubPath, `${destination}\n`);
