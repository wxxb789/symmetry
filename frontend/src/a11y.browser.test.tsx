import { cleanup, render } from "@solidjs/testing-library";
import axe from "axe-core";
import { createRouter, memoryHistory } from "@solidjs/router";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import "./styles/app.css";
import { PrimitivesFixture } from "./primitives/primitives-fixture.tsx";
import { LoginPage } from "./shell/login.tsx";
import { FIXTURE_WORKROOM, fixtureEventId } from "./workroom/fixture-data.ts";
import { createFixtureSource } from "./workroom/fixture-source.ts";
import { FixtureWorkroom } from "./workroom/fixture-workroom.tsx";
import type { WorkroomSource } from "./workroom/source.ts";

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

/** The inspector pane wrapper (the element made inert while collapsed). */
const inspector = (): HTMLElement | null => document.querySelector('aside[aria-label="Context inspector"]')?.parentElement?.parentElement ?? null;

afterEach(() => {
  cleanup();
  localStorage.clear();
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
      const button = [...document.querySelectorAll<HTMLElement>('[role="tab"]')].find((el) => el.textContent.startsWith(tab));
      if (button === undefined) throw new Error(`missing tab ${tab}`);
      await userEvent.click(button);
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

  it("amber status text in auto mode, two-layer elevated shadows, and keyboard collapse/reopen of the inspector", async () => {
    await page.viewport(1600, 1000);
    document.documentElement.dataset["theme"] = theme;
    let source: WorkroomSource | undefined;
    const driver = { driver_user_id: "u-bob", driver_revision: 3, execution_mode: "gdd", mode_generation: 1 } as const;
    render(() => <FixtureWorkroom source={() => (source = createFixtureSource({ cutSeq: 60, windowSize: 60, driver }))} />);
    await settle(800);
    if (source === undefined) throw new Error("fixture source not created");
    source.channel.receiveFrame({
      schema_version: "symmetry.v2.room_event",
      workroom_id: FIXTURE_WORKROOM,
      seq: 61,
      id: fixtureEventId(61),
      kind: "held_draft",
      author_kind: "agent",
      author_agent_profile: "codex",
      occurred_at: "2026-12-10T10:00:00Z",
      payload: { body: "Held for review before relay.", observed_room_seq: 60, room_seq: 61, turn_id: "t-held" },
    });
    source.view.sync();
    await settle(600);
    const held = [...document.querySelectorAll("span")].find((span) => span.textContent === "held draft");
    expect(held).toBeDefined();
    expect(document.querySelector('[aria-label="Execution mode: GDD Auto"]')).not.toBeNull();
    expect(await seriousViolations()).toEqual([]);

    const elevated = document.querySelector<HTMLElement>("form.dual-shadow");
    if (elevated === null) throw new Error("composer surface missing");
    const shadow = getComputedStyle(elevated).boxShadow;
    expect(shadow).not.toBe("none");
    // Dark: the two-layer Stitch shadow; light adds the bevel inset.
    expect(shadow.match(/rgba?\(/g)?.length ?? 0).toBeGreaterThanOrEqual(theme === "dark" ? 2 : 3);

    const splitter = document.querySelector<HTMLElement>('[role="separator"][aria-label="Resize inspector"]');
    if (splitter === null) throw new Error("splitter missing");
    splitter.focus();
    for (let press = 0; press < 20 && splitter.getAttribute("aria-valuetext") !== "Collapsed"; press += 1) {
      await userEvent.keyboard("{ArrowRight}");
      flush();
      const now = Number(splitter.getAttribute("aria-valuenow"));
      expect(now === 0 || (now >= 320 && now <= Number(splitter.getAttribute("aria-valuemax")))).toBe(true);
    }
    expect(splitter.getAttribute("aria-valuenow")).toBe("0");
    expect(splitter.getAttribute("aria-valuemin")).toBe("0");
    expect(inspector()?.hasAttribute("inert")).toBe(true);
    expect(await seriousViolations()).toEqual([]);
    await userEvent.keyboard("{ArrowLeft}");
    flush();
    expect(splitter.getAttribute("aria-valuenow")).toBe("320");
    expect(inspector()?.hasAttribute("inert")).toBe(false);
    expect(document.activeElement).toBe(splitter);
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
