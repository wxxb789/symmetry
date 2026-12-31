/** The `window`, `location`, `sessionStorage` and animation frames that node tests of browser-facing libraries need. */
import { vi } from "vitest";

export interface BrowserGlobals {
  /** Every URL passed to `window.location.assign`. */
  readonly assigned: string[];
  readonly session: Map<string, string>;
}

/** `setup.ts` removes the stubs after each test. Call after `vi.useFakeTimers()` to get the fake timers. */
export function stubBrowserGlobals(origin = "https://symmetry.example"): BrowserGlobals {
  const assigned: string[] = [];
  const session = new Map<string, string>();
  const url = new URL(origin);
  const location = { origin: url.origin, protocol: url.protocol, host: url.host, assign: (to: string) => void assigned.push(to) };
  vi.stubGlobal("location", location);
  vi.stubGlobal("window", { location, setTimeout: globalThis.setTimeout, clearTimeout: globalThis.clearTimeout });
  vi.stubGlobal("sessionStorage", {
    getItem: (key: string) => session.get(key) ?? null,
    setItem: (key: string, value: string) => void session.set(key, value),
    removeItem: (key: string) => void session.delete(key),
  });
  vi.stubGlobal("requestAnimationFrame", (callback: () => void) => setTimeout(callback, 0));
  vi.stubGlobal("cancelAnimationFrame", (handle: ReturnType<typeof setTimeout>) => clearTimeout(handle));
  return { assigned, session };
}
