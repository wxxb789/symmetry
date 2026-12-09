// Theme and Dynamic Text Size live on <html> so every surface, top-layer popups
// included, follows in 0 ms. index.html applies the persisted values before first
// paint (no flash of the wrong theme); these helpers keep them in sync afterwards.
import { readPreference, writePreference } from "../lib/persist.ts";

export type Theme = "dark" | "light";

export const TEXT_SCALE_MIN = 0.9;
export const TEXT_SCALE_MAX = 1.2;

export function readTheme(): Theme {
  return document.documentElement.dataset["theme"] === "light" ? "light" : "dark";
}

export function applyTheme(theme: Theme): void {
  document.documentElement.dataset["theme"] = theme;
  writePreference("theme", theme);
}

export function readTextScale(): number {
  const raw = Number.parseFloat(document.documentElement.style.getPropertyValue("--text-scale"));
  return Number.isFinite(raw) ? raw : 1;
}

export function applyTextScale(scale: number): number {
  const clamped = Math.min(TEXT_SCALE_MAX, Math.max(TEXT_SCALE_MIN, Math.round(scale * 20) / 20));
  document.documentElement.style.setProperty("--text-scale", String(clamped));
  writePreference("text-scale", String(clamped));
  return clamped;
}

export function initialPreferredTheme(): Theme {
  const stored = readPreference("theme");
  if (stored === "light" || stored === "dark") return stored;
  return window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
}
