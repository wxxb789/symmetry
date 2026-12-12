import { cleanup, render } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { PrimitivesFixture } from "./primitives-fixture.tsx";
import { Segmented } from "./tabs.tsx";
import { createSignal, flush } from "solid-js";

const settle = async (): Promise<void> => {
  flush();
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
};

const waitTransition = async (): Promise<void> => {
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, 320);
  await promise;
};

const LENS_ITEMS = [
  { value: "focused", label: "Focused" },
  { value: "trace", label: "Trace" },
  { value: "skim", label: "Skim" },
] as const;

describe("Step 1A primitives (Vite 8 + Solid 2 + @ui-sdk/solid)", () => {
  beforeEach(() => {
    document.documentElement.dataset["theme"] = "dark";
  });
  afterEach(() => {
    cleanup();
  });

  it("traps focus inside the dialog, keeps <For>/<Show> live, closes on Escape and returns focus", async () => {
    const view = render(() => <PrimitivesFixture />);
    const trigger = view.getByRole("button", { name: "Open dialog" });
    await userEvent.click(trigger);
    await settle();
    const dialog = view.getByRole("dialog", { name: "Inspector sections" });
    expect(dialog.contains(document.activeElement)).toBe(true);
    for (let i = 0; i < 6; i += 1) {
      await userEvent.keyboard("{Tab}");
      expect(dialog.contains(document.activeElement)).toBe(true);
    }
    await userEvent.click(view.getByRole("button", { name: "Add section" }));
    await settle();
    expect(view.getByTestId("dialog-items").children).toHaveLength(3);
    expect(view.getByTestId("dialog-extra").textContent).toContain("Extra sections");
    await userEvent.keyboard("{Escape}");
    await settle();
    await new Promise((resolve) => setTimeout(resolve, 400));
    expect(view.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });

  it("dismisses the popover on an outside press and on Escape", async () => {
    const view = render(() => <PrimitivesFixture />);
    const trigger = view.getByRole("button", { name: "Citation" });
    await userEvent.click(trigger);
    await settle();
    expect(view.getByRole("dialog", { name: "SYM-118 #t24" })).toBeTruthy();
    await userEvent.click(document.body, { position: { x: 1300, y: 900 } });
    await settle();
    await new Promise((resolve) => setTimeout(resolve, 400));
    expect(view.queryByRole("dialog", { name: "SYM-118 #t24" })).toBeNull();
    await userEvent.click(trigger);
    await settle();
    expect(view.getByRole("dialog", { name: "SYM-118 #t24" })).toBeTruthy();
    await userEvent.keyboard("{Escape}");
    await settle();
    await new Promise((resolve) => setTimeout(resolve, 400));
    expect(view.queryByRole("dialog", { name: "SYM-118 #t24" })).toBeNull();
  });

  it("re-themes open top-layer content in place when <html data-theme> flips", async () => {
    const view = render(() => <PrimitivesFixture />);
    await userEvent.click(view.getByRole("button", { name: "Open dialog" }));
    await settle();
    const dialog = view.getByRole("dialog", { name: "Inspector sections" });
    const dark = getComputedStyle(dialog).color;
    document.documentElement.dataset["theme"] = "light";
    const light = getComputedStyle(dialog).color;
    expect(dark).toBe("rgb(242, 241, 236)");
    expect(light).toBe("rgb(23, 22, 20)");
    expect(view.getByRole("dialog", { name: "Inspector sections" })).toBe(dialog);
  });

  it("renders .sym-segmented-indicator with non-zero width and visible opacity across value changes", async () => {
    const [lens, setLens] = createSignal<"focused" | "trace" | "skim">("focused");
    const view = render(() => (
      <div class="p-lg">
        <Segmented label="Reading lens" items={LENS_ITEMS} value={lens()} onChange={(next) => setLens(next)} />
      </div>
    ));
    await settle();
    await waitTransition();
    const indicator = view.container.querySelector<HTMLElement>(".sym-segmented-indicator");
    expect(indicator).not.toBeNull();
    if (indicator === null) return;
    const initialStyle = getComputedStyle(indicator);
    expect(indicator.getBoundingClientRect().width).toBeGreaterThan(20);
    expect(Number(initialStyle.opacity)).toBe(1);
    const initialX = indicator.getBoundingClientRect().left;

    const traceBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Trace");
    expect(traceBtn).toBeDefined();
    if (traceBtn !== undefined) await userEvent.click(traceBtn);
    await settle();
    await waitTransition();
    expect(traceBtn?.getAttribute("aria-checked")).toBe("true");
    expect(indicator.getBoundingClientRect().left).toBeGreaterThan(initialX);
    expect(indicator.getBoundingClientRect().width).toBeGreaterThan(20);
    expect(Number(getComputedStyle(indicator).opacity)).toBe(1);
  });
});
