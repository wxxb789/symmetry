import { createHash } from "node:crypto";

/** Every inline `<script>` in the portal shell, hashed exactly as a CSP `script-src` source. */
export function inlineScriptHashes(html: string): string[] {
  const hashes: string[] = [];
  for (const match of html.matchAll(/<script(?<attributes>[^>]*)>(?<body>[\s\S]*?)<\/script>/g)) {
    if (/\bsrc\s*=/i.test(match.groups?.attributes ?? "")) continue;
    hashes.push(`sha256-${createHash("sha256").update(match.groups?.body ?? "", "utf8").digest("base64")}`);
  }
  return hashes;
}

export function cspDirective(csp: string, directive: string): string | null {
  const match = new RegExp(`(?:^|;)\\s*${directive}\\s+([^;]+)`, "i").exec(csp);
  return match?.[1]?.trim() ?? null;
}

/** The CSP `script-src` hash list and the portal shell must agree in both directions. */
export function assertCspPinsFrontend(html: string, csp: string): void {
  const scriptSrc = cspDirective(csp, "script-src");
  if (scriptSrc === null) throw new Error("Content-Security-Policy has no script-src directive");
  if (scriptSrc.includes("unsafe-inline")) throw new Error("Content-Security-Policy script-src must not allow unsafe-inline");
  if (scriptSrc.includes("unsafe-eval")) throw new Error("Content-Security-Policy script-src must not allow unsafe-eval");
  const expected = inlineScriptHashes(html);
  if (expected.length !== 1) {
    throw new Error(`frontend/index.html must contain exactly one inline theme-boot script, found ${String(expected.length)}`);
  }
  for (const hash of expected) {
    if (!scriptSrc.includes(`'${hash}'`)) {
      throw new Error(`Content-Security-Policy script-src must pin the portal inline script hash '${hash}'`);
    }
  }
  for (const hash of scriptSrc.match(/sha256-[A-Za-z0-9+/=]+/g) ?? []) {
    if (!expected.includes(hash)) throw new Error(`Content-Security-Policy carries a stale inline script hash ${hash}`);
  }
}

/** The hash list a served `script-src` must carry: exactly the portal shell's inline scripts. */
export function assertServedCspHashes(csp: string, expected: readonly string[]): void {
  const scriptSrc = cspDirective(csp, "script-src");
  if (scriptSrc === null) throw new Error("Content-Security-Policy has no script-src directive");
  const served = [...new Set(scriptSrc.match(/sha256-[A-Za-z0-9+/=]+/g) ?? [])].sort();
  const wanted = [...expected].sort();
  if (served.join(",") !== wanted.join(",")) {
    throw new Error(`served Content-Security-Policy script-src hashes are ${JSON.stringify(served)}, want ${JSON.stringify(wanted)}`);
  }
}
