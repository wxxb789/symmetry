import { readFileSync } from "node:fs";
import path from "node:path";

/** The release version from control/mix.exs, so no smoke or image hardcodes it. */
export function controlVersion(root: string): string {
  const mix = readFileSync(path.join(root, "control", "mix.exs"), "utf8");
  const versions = [...mix.matchAll(/\bversion:\s*"([^"]+)"/g)].map((match) => match[1]);
  const version = versions.length === 1 ? versions[0] : undefined;
  if (version === undefined || !/^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/.test(version)) {
    throw new Error(`control/mix.exs must declare exactly one semver version, found ${JSON.stringify(versions)}`);
  }
  return version;
}
