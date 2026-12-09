// Gate 5 accessibility half (Vitest Browser): axe-core WCAG 2.1 A/AA over the real
// shell + Workroom (fixture-fed), the command palette, the sign-in page and the
// Step 1A primitives, in BOTH themes. Serious and critical findings fail.
import { cleanup, render } from "@solidjs/testing-library";
import axe from "axe-core";
import { createRouter, memoryHistory } from "@solidjs/router";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import "./styles/app.css";
import { PrimitivesFixture } from "./primitives/primitives-fixture.tsx";
import { LoginPage } from "./shell/login.tsx";
import { createFixtureSource } from "./workroom/fixture-source.ts";
import { FixtureWorkroom } from "./workroom/fixture-workroom.tsx";

const THEMES = ["dark", "light"] as const;

async function settle(ms = 400): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

async function seriousViolations(): Promise<{ id: string; impact: string | null | undefined; nodes: string[] }[]> {
  const result = await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] } });
  return result.violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .map((v) => ({ id: v.id, impact: v.impact, nodes: v.nodes.slice(0, 3).map((n) => `${n.target.join(" ")}: ${n.any[0]?.message ?? ""}`) }));
}

afterEach(() => {
  cleanup();
});

describe.each(THEMES)("axe-core WCAG 2.1 AA (%s)", (theme) => {
  it("workroom shell with streaming tail, inspector, splitter and composer", async () => {
    await page.viewport(1600, 1000);
    document.documentElement.dataset["theme"] = theme;
    render(() => <FixtureWorkroom source={() => createFixtureSource({ cutSeq: 400, windowSize: 400, activeTurns: [{ run_id: "r", turn_id: "t" }] })} />);
    await settle(1200);
    expect(document.querySelector("[data-row-key]")).not.toBeNull();
    expect(await seriousViolations()).toEqual([]);
    for (const tab of ["Plan", "Participants", "Memory"]) {
      await userEvent.click(document.querySelector<HTMLElement>(`[role="tab"]:nth-child(${String(["Plan", "Diff", "Participants", "Memory"].indexOf(tab) + 1)})`) ?? document.body);
      await settle(150);
      expect(await seriousViolations()).toEqual([]);
    }
  });

  it("command palette opened with the keyboard restores focus on Escape", async () => {
    document.documentElement.dataset["theme"] = theme;
    render(() => <FixtureWorkroom source={() => createFixtureSource({ cutSeq: 50, windowSize: 50 })} />);
    await settle(600);
    const composer = document.querySelector<HTMLTextAreaElement>("textarea");
    composer?.focus();
    await userEvent.keyboard("{Control>}k{/Control}");
    await settle();
    const dialog = document.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog?.contains(document.activeElement)).toBe(true);
    expect(await seriousViolations()).toEqual([]);
    await userEvent.keyboard("{Escape}");
    await settle();
    expect(document.activeElement).toBe(composer);
  });

  it("sign-in page and Step 1A primitives", async () => {
    document.documentElement.dataset["theme"] = theme;
    const Router = createRouter({ history: memoryHistory("/portal/login"), base: "/portal", routes: [{ path: "/login", component: LoginPage }] });
    render(() => <Router>{(props) => props.children}</Router>);
    await settle();
    expect(await seriousViolations()).toEqual([]);
    cleanup();
    const view = render(() => <PrimitivesFixture />);
    await userEvent.click(view.getByRole("button", { name: "Open dialog" }));
    await settle();
    expect(await seriousViolations()).toEqual([]);
  });
});
