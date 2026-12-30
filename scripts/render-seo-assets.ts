// Render the Symmetry SEO/Open Graph images from the HTML designs in
// docs/assets/seo. Each page is captured at 2x device scale and downsampled
// with a high-quality filter so text and edges stay crisp at 1x.
//
// Usage (from the repository root):
//   bun scripts/render-seo-assets.ts
//
// Playwright is resolved from frontend/node_modules (installed through the root
// pnpm workspace: `pnpm install --frozen-lockfile`, then
// `pnpm --filter @symmetry/frontend exec playwright install chromium`), the root
// node_modules, or the pnpm global root, in that order. The downscale step needs
// Python 3 with Pillow.
import { mkdir, rm } from "node:fs/promises";
import { createRequire } from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { assertOk, MissingToolError, runProcess } from "../.harness/lib/process.ts";

interface SeoPage {
  goto(url: string, options: { waitUntil: "load" }): Promise<unknown>;
  evaluate(expression: string): Promise<unknown>;
  screenshot(options: { path: string; clip: { x: number; y: number; width: number; height: number } }): Promise<unknown>;
  close(): Promise<void>;
}

interface SeoBrowser {
  newPage(options: { viewport: { width: number; height: number }; deviceScaleFactor: number }): Promise<SeoPage>;
  close(): Promise<void>;
}

interface SeoChromium {
  launch(options?: { channel?: string }): Promise<SeoBrowser>;
}

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const seoDir = path.join(repoRoot, "docs", "assets", "seo");
const outDir = path.join(repoRoot, "docs", "assets");
const tmpDir = path.join(seoDir, ".tmp");

const pnpmGlobalRoot = async (): Promise<string> => {
  try {
    const result = await runProcess("pnpm", ["root", "-g"], { timeoutMs: 60_000 });
    return result.code === 0 ? result.stdout.trim() : "";
  } catch (error) {
    if (error instanceof MissingToolError) return "";
    throw error;
  }
};

const resolvePlaywright = async (): Promise<{ chromium: SeoChromium }> => {
  const require = createRequire(import.meta.url);
  const candidates = [path.join(repoRoot, "frontend", "node_modules"), path.join(repoRoot, "node_modules")];
  const globalRoot = await pnpmGlobalRoot();
  if (globalRoot.length > 0) candidates.push(globalRoot);
  for (const base of candidates) {
    for (const name of ["@playwright/test", "playwright"]) {
      try {
        return require(require.resolve(name, { paths: [base] }));
      } catch {
        // Try the next candidate.
      }
    }
  }
  throw new Error("Playwright not found. Run `pnpm install --frozen-lockfile` from the repository root (and `pnpm --filter @symmetry/frontend exec playwright install chromium` for the browser build), or install the playwright package.");
};

const { chromium } = await resolvePlaywright();

const targets = [
  { html: "banner.html", out: "symmetry-banner.png", width: 1600, height: 400 },
  { html: "social-preview.html", out: "symmetry-social-preview.png", width: 1280, height: 640 },
];

const scale = 2;

async function launchBrowser(): Promise<SeoBrowser> {
  try {
    return await chromium.launch();
  } catch (error) {
    // Fall back to a system Chrome install when the bundled Playwright build
    // is not downloaded (for example on a machine that only has Chrome).
    try {
      return await chromium.launch({ channel: "chrome" });
    } catch {
      throw error;
    }
  }
}

await mkdir(tmpDir, { recursive: true });
const browser = await launchBrowser();

for (const target of targets) {
  const page = await browser.newPage({
    viewport: { width: target.width, height: target.height },
    deviceScaleFactor: scale,
  });
  await page.goto(`file://${path.join(seoDir, target.html)}`, { waitUntil: "load" });
  await page.evaluate("document.fonts.ready");
  const raw = path.join(tmpDir, `${target.out}.2x.png`);
  await page.screenshot({ path: raw, clip: { x: 0, y: 0, width: target.width, height: target.height } });
  await page.close();

  // Supersampled downscale to the exact 1x target size.
  const out = path.join(outDir, target.out);
  assertOk(await runProcess("python3", [
    "-c",
    [
      "import sys",
      "from PIL import Image",
      "src, dst, w, h = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])",
      "im = Image.open(src).convert('RGB')",
      "im = im.resize((w, h), Image.LANCZOS)",
      "im.save(dst, 'PNG', optimize=True)",
    ].join("\n"),
    raw,
    out,
    String(target.width),
    String(target.height),
  ], { timeoutMs: 120_000 }));
  console.log(`wrote ${path.relative(repoRoot, out)} (${String(target.width)}x${String(target.height)})`);
}

await browser.close();
await rm(tmpDir, { recursive: true, force: true });
