import { render } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { userEvent } from "vitest/browser";
import "../styles/app.css";
import { PrimitivesFixture } from "./primitives-fixture.tsx";
import { flush } from "solid-js";

const settle = async (): Promise<void> => {
  flush();
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
};

describe("Step 1A primitives (Vite 8 + Solid 2 + @ui-sdk/solid)", () => {
  beforeEach(() => {
    document.documentElement.dataset["theme"] = "dark";
  });
  afterEach(() => {
    document.body.innerHTML = "";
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
});
