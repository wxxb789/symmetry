// Shiki in a Web Worker. Returns structured dual-theme token arrays — never HTML —
// so the main thread renders code as text nodes (frontend-solid2-ui-dx.md §1.1).
/// <reference lib="webworker" />
import { createHighlighterCore } from "shiki/core";
import { createJavaScriptRegexEngine } from "shiki/engine/javascript";
import type { HighlightRequest, HighlightResponse, TokenLine } from "../lib/highlight-protocol.ts";

const LANGS: Record<string, string> = {
  ts: "typescript",
  typescript: "typescript",
  tsx: "tsx",
  js: "javascript",
  javascript: "javascript",
  ex: "elixir",
  exs: "elixir",
  elixir: "elixir",
  go: "go",
  diff: "diff",
  json: "json",
  sh: "shellscript",
  bash: "shellscript",
  shell: "shellscript",
};

const highlighter = createHighlighterCore({
  themes: [import("shiki/themes/github-dark-default.mjs"), import("shiki/themes/github-light-default.mjs")],
  langs: [
    import("shiki/langs/typescript.mjs"),
    import("shiki/langs/tsx.mjs"),
    import("shiki/langs/javascript.mjs"),
    import("shiki/langs/elixir.mjs"),
    import("shiki/langs/go.mjs"),
    import("shiki/langs/diff.mjs"),
    import("shiki/langs/json.mjs"),
    import("shiki/langs/shellscript.mjs"),
  ],
  engine: createJavaScriptRegexEngine(),
});

const scope = self as unknown as DedicatedWorkerGlobalScope;

// Stitch `--color-code-well` per theme (visual-system-stitch.md). Theme colors that
// fall under WCAG AA 4.5:1 against the well are nudged toward the ink pole until
// they pass, so every token stays readable at 12px in both themes.
const CODE_WELL = { light: [0xf3, 0xf0, 0xea], dark: [0x0e, 0x10, 0x15] } as const;
const MIN_CONTRAST = 4.6;
const contrastCache = new Map<string, string>();

function luminance(rgb: readonly number[]): number {
  const [r = 0, g = 0, b = 0] = rgb.map((c) => {
    const v = c / 255;
    return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function readable(color: string, theme: keyof typeof CODE_WELL): string {
  if (!/^#[0-9a-f]{6}$/i.test(color)) return color;
  const key = `${theme}${color}`;
  const cached = contrastCache.get(key);
  if (cached !== undefined) return cached;
  const bg = luminance(CODE_WELL[theme]);
  const pole = theme === "light" ? 0 : 255;
  let rgb = [1, 3, 5].map((i) => Number.parseInt(color.slice(i, i + 2), 16));
  for (let step = 0; step < 20; step += 1) {
    const fg = luminance(rgb);
    if ((Math.max(fg, bg) + 0.05) / (Math.min(fg, bg) + 0.05) >= MIN_CONTRAST) break;
    rgb = rgb.map((c) => Math.round(c + (pole - c) * 0.1));
  }
  const result = `#${rgb.map((c) => c.toString(16).padStart(2, "0")).join("")}`;
  contrastCache.set(key, result);
  return result;
}

scope.addEventListener("message", (event: MessageEvent<HighlightRequest>) => {
  const request = event.data;
  void highlighter.then((h) => {
    const lang = LANGS[request.lang.toLowerCase()];
    let response: HighlightResponse;
    if (lang === undefined) {
      response = { id: request.id, lines: null };
    } else {
      const tokens = h.codeToTokensWithThemes(request.code, {
        lang,
        themes: { light: "github-light-default", dark: "github-dark-default" },
      });
      const lines: TokenLine[] = tokens.map((line) =>
        line.map((token) => ({
          content: token.content,
          lightColor: readable(token.variants["light"]?.color ?? "", "light"),
          darkColor: readable(token.variants["dark"]?.color ?? "", "dark"),
          fontStyle: token.variants["dark"]?.fontStyle ?? 0,
        })),
      );
      response = { id: request.id, lines };
    }
    scope.postMessage(response);
  });
});
