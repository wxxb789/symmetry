import { render } from "@solidjs/testing-library";
import { createSignal } from "solid-js";
import { expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import { PrimitivesFixture } from "./primitives-fixture.tsx";
import { SelectPopover } from "./select-popover.tsx";
import { Segmented } from "./tabs.tsx";

const dialog = () => page.getByRole("dialog");

it("dialog traps focus, stays reactive, closes on Escape and returns focus to its trigger", async () => {
  render(() => <PrimitivesFixture />);
  const trigger = page.getByRole("button", { name: "Open dialog" });
  await trigger.click();
  await page.getByRole("button", { name: "Add section" }).click();
  await expect.element(page.getByTestId("dialog-extra")).toBeVisible();
  for (let i = 0; i < 4; i += 1) {
    await userEvent.tab();
    expect(dialog().element().contains(document.activeElement)).toBe(true);
  }
  await userEvent.keyboard("{Escape}");
  await expect.poll(() => dialog().query()).toBeNull();
  await expect.poll(() => document.activeElement).toBe(trigger.element());
});

it.each([
  { how: "an outside press", dismiss: () => page.getByRole("button", { name: /^Theme/ }).click() },
  { how: "Escape", dismiss: () => userEvent.keyboard("{Escape}") },
])("popover dismisses on $how", async ({ dismiss }) => {
  render(() => <PrimitivesFixture />);
  await page.getByRole("button", { name: "Citation" }).click();
  await expect.element(page.getByText("3 source sessions verified.")).toBeVisible();
  await dismiss();
  await expect.poll(() => page.getByText("3 source sessions verified.").query()).toBeNull();
});

it("re-themes open top-layer content without remounting when data-theme flips", async () => {
  document.documentElement.dataset["theme"] = "dark";
  render(() => <PrimitivesFixture />);
  await page.getByRole("button", { name: "Open dialog" }).click();
  await expect.element(dialog()).toBeVisible();
  const open = dialog().element();
  const color = (): string => getComputedStyle(open).color;
  const dark = color();
  document.documentElement.dataset["theme"] = "light";
  await expect.poll(color).not.toBe(dark);
  expect(dialog().element()).toBe(open);
});

const box = (el: Element) => el.getBoundingClientRect();

it("segmented control's indicator is visible and follows the checked radio", async () => {
  const [value, setValue] = createSignal<"a" | "b">("a");
  const items = [{ value: "a", label: "Alpha" }, { value: "b", label: "Beta wide" }] as const;
  const { container } = render(() => <Segmented label="Lens" items={items} value={value()} onChange={setValue} />);
  const indicator = container.querySelector(".sym-segmented-indicator") as HTMLElement;
  const offset = (name: string): number => {
    const radio = box(page.getByRole("radio", { name }).element());
    return Math.abs(box(indicator).left - radio.left) + Math.abs(box(indicator).width - radio.width);
  };
  await expect.element(indicator).toBeVisible();
  await expect.poll(() => offset("Alpha")).toBeLessThan(2);
  await page.getByRole("radio", { name: "Beta wide" }).click();
  await expect.poll(() => offset("Beta wide")).toBeLessThan(2);
});

const focused = (): string | null | undefined => document.activeElement?.textContent;

it("select popover is a keyboard-driven combobox and listbox", async () => {
  const [value, setValue] = createSignal("b");
  const chosen: string[] = [];
  const choose = (next: string): void => {
    chosen.push(next);
    setValue(next);
  };
  const options = ["a", "b", "c"].map((v) => ({ value: v, label: v.toUpperCase() }));
  render(() => <SelectPopover ariaLabel="Pick" placeholder="Pick" includeClear={false} value={value()} options={options} onChange={choose} />);
  const combobox = page.getByRole("combobox", { name: "Pick" });
  const trigger = combobox.element() as HTMLElement;
  const listboxId = trigger.getAttribute("aria-controls");
  // Park the pointer on the trigger: hovering an option would move the highlight.
  await combobox.hover();
  trigger.focus();
  await userEvent.keyboard("{ArrowDown}");
  await expect.poll(focused).toBe("B");
  expect(page.getByRole("listbox").element().id).toBe(listboxId);
  for (const [key, label] of [["ArrowDown", "C"], ["ArrowDown", "A"], ["ArrowUp", "C"], ["Home", "A"], ["End", "C"]]) {
    await userEvent.keyboard(`{${key as string}}`);
    expect(focused()).toBe(label);
    expect(trigger.getAttribute("aria-activedescendant")).toBe(document.activeElement?.id);
  }
  await userEvent.keyboard("{Enter}");
  await expect.poll(() => document.activeElement).toBe(trigger);
  expect(chosen).toEqual(["c"]);

  await userEvent.keyboard("{Home}");
  await expect.poll(focused).toBe("A");
  await userEvent.keyboard("{Escape}");
  await expect.poll(() => document.activeElement).toBe(trigger);
  expect(chosen).toEqual(["c"]);
});
