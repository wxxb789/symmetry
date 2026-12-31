/** Rendering helpers for `*.browser.test.tsx`. */
import { createRouter, memoryHistory, useLocation, type RouteDefinition } from "@solidjs/router";
import { render } from "@solidjs/testing-library";
import type { Component } from "solid-js";
import axe from "axe-core";
import type { SessionUser } from "../lib/contract.ts";
import { AppShell } from "../shell/app-shell.tsx";
import { USER } from "./wire.ts";

export interface RouteOptions {
  /** Route table relative to `/portal`; by default `ui` renders at every path. */
  readonly routes?: RouteDefinition[];
  /** Wraps `ui` in the authenticated `AppShell`; `true` signs in `USER`. */
  readonly shell?: boolean | SessionUser;
}

export type Rendered = ReturnType<typeof render> & {
  /** The router's current pathname and query. */
  readonly location: () => string;
};

/** Renders `ui` under a memory router at `path` (e.g. `/portal/sessions?q=x`). */
export function renderAtRoute(path: string, ui: Component, options: RouteOptions = {}): Rendered {
  const user = options.shell === true ? USER : options.shell || null;
  let read = (): string => path;
  const Ui = ui;
  const Page: Component =
    user === null
      ? Ui
      : () => (
          <AppShell user={user}>
            <Ui />
          </AppShell>
        );
  const Router = createRouter({
    history: memoryHistory(path),
    base: "/portal",
    routes: options.routes ?? [{ path: "*rest", component: Page }],
  });
  const result = render(() => (
    <Router>
      {(routed) => {
        const location = useLocation();
        read = () => `${location.pathname}${location.search}`;
        return routed.children;
      }}
    </Router>
  ));
  return { ...result, location: () => read() };
}

/** axe-core violations of serious or critical impact, as `rule: targets` lines for a readable failure. */
export async function seriousViolations(context: Element = document.body): Promise<string[]> {
  const { violations } = await axe.run(context);
  return violations
    .filter((violation) => violation.impact === "serious" || violation.impact === "critical")
    .map((violation) => `${violation.id}: ${violation.nodes.map((node) => node.target.join(" ")).join(", ")}`);
}
