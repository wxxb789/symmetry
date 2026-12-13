import { readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";

export interface BundleSource {
  file: string;
  source: string;
}

export interface BundleFinding {
  file: string;
  finding: string;
}

/** A strict-CSP SPA may not ship a code-generating validator or `new Function`. */
const FORBIDDEN: ReadonlyArray<{ label: string; pattern: RegExp }> = [
  { label: "ajv", pattern: /\bajv\b/i },
  { label: "new Function", pattern: /\bnew\s+Function\s*\(/ },
  { label: "eval", pattern: /(?<![\w$])eval\s*\(|\.\s*eval\s*\(/ },
];

export function scanBundleSource(file: string, source: string): BundleFinding[] {
  return FORBIDDEN.filter((rule) => rule.pattern.test(source)).map((rule) => ({ file, finding: rule.label }));
}

/** Every built script under the SPA output directory, so the scan can never pass on an empty set. */
export function bundleScripts(distDir: string): BundleSource[] {
  const scripts: BundleSource[] = [];
  const walk = (directory: string): void => {
    for (const entry of readdirSync(directory, { withFileTypes: true })) {
      const full = path.join(directory, entry.name);
      if (entry.isDirectory()) {
        walk(full);
        continue;
      }
      if (!entry.name.endsWith(".js")) continue;
      if (!statSync(full).isFile()) continue;
      scripts.push({ file: full, source: readFileSync(full, "utf8") });
    }
  };
  walk(distDir);
  return scripts;
}
