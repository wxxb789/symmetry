import { spawnSync } from "node:child_process";
import { createReadStream, existsSync, mkdtempSync, readFileSync, rmSync, statSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import type { Page } from "playwright";

interface AxeViolation {
  id: string;
  impact: string | null;
  nodes: unknown[];
  help: string;
}

interface StoryReport {
  id: string;
  theme: string;
  violations: Array<{ id: string; impact: string | null; nodes: number; help: string }>;
}

interface Step1aReport {
  theme: string;
  focusTrapped: boolean;
  dynamicItems: number;
  focusReturned: boolean;
  popoverOutsideDismissed: boolean;
  themeSwitchColors: string[];
  openDialogSeriousViolations: number;
  ok: boolean;
}

declare global {
  interface Window {
    axe: {
      run(context: Document, options: { runOnly: { type: string; values: string[] } }): Promise<{ violations: AxeViolation[] }>;
    };
  }
}

const root = fileURLToPath(new URL("..", import.meta.url));
const storybookBin = path.join(root, "node_modules/storybook/dist/bin/dispatcher.js");
const staticArg = process.argv.indexOf("--static");
let staticDir = staticArg > 0 ? process.argv[staticArg + 1] : undefined;
const ownsStaticDir = staticDir === undefined;
if (staticDir === undefined) {
  staticDir = mkdtempSync(path.join(tmpdir(), "symmetry-storybook-"));
  const started = performance.now();
  const build = spawnSync(process.execPath, [storybookBin, "build", "--quiet", "-o", staticDir], { cwd: root, stdio: "inherit" });
  if (build.status !== 0) process.exit(build.status ?? 1);
  console.log(`storybook build: ${String(Math.round(performance.now() - started))} ms -> ${staticDir}`);
}

const types: Record<string, string> = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".json": "application/json", ".svg": "image/svg+xml", ".woff2": "font/woff2" };
const server = createServer((req, res) => {
  const url = new URL(req.url ?? "/", "http://localhost");
  let file = path.join(staticDir, decodeURIComponent(url.pathname));
  if (existsSync(file) && statSync(file).isDirectory()) file = path.join(file, "index.html");
  if (!file.startsWith(staticDir) || !existsSync(file)) {
    res.writeHead(404).end();
    return;
  }
  res.writeHead(200, { "content-type": types[path.extname(file)] ?? "application/octet-stream" });
  createReadStream(file).pipe(res);
});
await new Promise<void>((resolve) => {
  server.listen(0, "127.0.0.1", () => {
    resolve();
  });
});
const address = server.address();
const origin = `http://127.0.0.1:${String(typeof address === "object" && address ? address.port : 0)}`;

const axeSource = readFileSync(path.join(root, "node_modules/axe-core/axe.min.js"), "utf8");
const index = JSON.parse(readFileSync(path.join(staticDir, "index.json"), "utf8")) as { entries: Record<string, { id: string; type: string }> };
const stories = Object.values(index.entries).filter((entry) => entry.type === "story");

const browser = await chromium.launch();
const page: Page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
const pageErrors: string[] = [];
page.on("pageerror", (error) => pageErrors.push(String(error)));

async function openStory(id: string, theme: string): Promise<void> {
  // The gate runs axe itself; prevent the addon's automatic scan from racing it.
  const query = new URLSearchParams({ id, viewMode: "story", globals: `theme:${theme};a11y.manual:!true` });
  await page.goto(`${origin}/iframe.html?${query}`);
  await page.waitForFunction(() => (document.querySelector("#storybook-root")?.childElementCount ?? 0) > 0, null, { timeout: 15_000 });
  await page.waitForFunction((t) => document.documentElement.dataset["theme"] === t, theme);
}

async function runAxe(): Promise<StoryReport["violations"]> {
  if (!(await page.evaluate(() => "axe" in window))) await page.addScriptTag({ content: axeSource });
  return page.evaluate(async () => {
    const result = await window.axe.run(document, {
      runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] },
    });
    return result.violations.map((v) => ({ id: v.id, impact: v.impact, nodes: v.nodes.length, help: v.help }));
  });
}

const report: { stories: StoryReport[]; step1a: Step1aReport[]; pageErrors: string[] } = { stories: [], step1a: [], pageErrors };
let blocking = 0;
for (const story of stories) {
  for (const theme of ["dark", "light"]) {
    await openStory(story.id, theme);
    const violations = await runAxe();
    const serious = violations.filter((violation) => violation.impact === "serious" || violation.impact === "critical");
    blocking += serious.length;
    if (serious.length > 0) console.error(`${story.id} (${theme}): ${serious.map((violation) => violation.id).join(", ")}`);
    report.stories.push({ id: story.id, theme, violations });
  }
}

const fixture = stories.find((story) => story.id.startsWith("primitives-step-1a-fixture"));
if (fixture !== undefined) {
  for (const theme of ["dark", "light"]) {
    await openStory(fixture.id, theme);
    const trigger = page.getByRole("button", { name: "Open dialog" });
    await trigger.click();
    const dialog = page.getByRole("dialog", { name: "Inspector sections" });
    await dialog.waitFor();
    let trapped = true;
    for (let i = 0; i < 6; i += 1) {
      await page.keyboard.press("Tab");
      trapped &&= await dialog.evaluate((el) => el.contains(document.activeElement));
    }
    await page.getByRole("button", { name: "Add section" }).click();
    const items = await page.getByTestId("dialog-items").locator("li").count();
    const axeOpen = await runAxe();
    const before = await dialog.evaluate((el) => getComputedStyle(el).color);
    await page.evaluate((t) => (document.documentElement.dataset["theme"] = t), theme === "dark" ? "light" : "dark");
    const after = await dialog.evaluate((el) => getComputedStyle(el).color);
    await page.evaluate((t) => (document.documentElement.dataset["theme"] = t), theme);
    await page.keyboard.press("Escape");
    await dialog.waitFor({ state: "detached" });
    const focusReturned = await trigger.evaluate((el) => el === document.activeElement);
    await page.getByRole("button", { name: "Citation" }).click();
    const popover = page.getByRole("dialog", { name: "SYM-118 #t24" });
    await popover.waitFor();
    await page.mouse.click(1300, 900);
    await popover.waitFor({ state: "detached" });
    const result = {
      theme,
      focusTrapped: trapped,
      dynamicItems: items,
      focusReturned,
      popoverOutsideDismissed: true,
      themeSwitchColors: [before, after],
      openDialogSeriousViolations: axeOpen.filter((violation) => violation.impact === "serious" || violation.impact === "critical").length,
    };
    const ok = trapped && items === 3 && focusReturned && before !== after && result.openDialogSeriousViolations === 0;
    if (!ok) blocking += 1;
    report.step1a.push({ ...result, ok });
  }
}

await browser.close();
server.close();
if (ownsStaticDir) rmSync(staticDir, { recursive: true, force: true });
console.log(JSON.stringify(report, null, 2));
const summary = `storybook gate: ${String(stories.length)} stories x 2 themes, ${String(blocking)} blocking findings, ${String(pageErrors.length)} page errors`;
const ok = blocking === 0 && pageErrors.length === 0;
if (ok) console.log(summary);
else console.error(summary);
process.exit(ok ? 0 : 1);
