// Shell-level view state: rail and inspector visibility, inspector width, theme and
// Dynamic Text Size. Every value persists in localStorage (frontend-solid2-ui-dx.md §3.1.3).
import { createContext, createSignal, type Accessor } from "solid-js";
import { readPreference, writePreference } from "../lib/persist.ts";
import { applyTextScale, applyTheme, readTextScale, readTheme, type Theme } from "./theme.ts";

export const INSPECTOR_DEFAULT = 460;
export const INSPECTOR_MIN = 320;
export const INSPECTOR_MAX = 560;

export interface ShellState {
  readonly railCollapsed: Accessor<boolean>;
  readonly toggleRail: () => void;
  readonly inspectorOpen: Accessor<boolean>;
  readonly setInspectorOpen: (open: boolean) => void;
  readonly inspectorWidth: Accessor<number>;
  readonly setInspectorWidth: (width: number) => void;
  readonly theme: Accessor<Theme>;
  readonly toggleTheme: () => void;
  readonly textScale: Accessor<number>;
  readonly stepTextScale: (delta: number) => void;
}

export const ShellContext = createContext<ShellState>();

export function createShellState(): ShellState {
  const storedWidth = Number(readPreference("inspector-width"));
  const [railCollapsed, setRailCollapsed] = createSignal(readPreference("rail-collapsed") === "1");
  const [inspectorOpen, setInspectorOpenSignal] = createSignal(readPreference("inspector-open") !== "0");
  const [inspectorWidth, setInspectorWidthSignal] = createSignal(
    Number.isFinite(storedWidth) && storedWidth >= INSPECTOR_MIN && storedWidth <= INSPECTOR_MAX ? storedWidth : INSPECTOR_DEFAULT,
  );
  const [theme, setTheme] = createSignal<Theme>(readTheme());
  const [textScale, setTextScale] = createSignal(readTextScale());
  return {
    railCollapsed,
    toggleRail: () => {
      const next = !railCollapsed();
      setRailCollapsed(next);
      writePreference("rail-collapsed", next ? "1" : "0");
    },
    inspectorOpen,
    setInspectorOpen: (open) => {
      setInspectorOpenSignal(open);
      writePreference("inspector-open", open ? "1" : "0");
    },
    inspectorWidth,
    setInspectorWidth: (width) => {
      const clamped = Math.round(Math.min(INSPECTOR_MAX, Math.max(INSPECTOR_MIN, width)));
      setInspectorWidthSignal(clamped);
      writePreference("inspector-width", String(clamped));
    },
    theme,
    toggleTheme: () => {
      const next: Theme = theme() === "dark" ? "light" : "dark";
      applyTheme(next);
      setTheme(next);
    },
    textScale,
    stepTextScale: (delta) => setTextScale(applyTextScale(textScale() + delta)),
  };
}
