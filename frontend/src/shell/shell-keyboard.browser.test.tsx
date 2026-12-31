import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import { createTestRoom } from "../test-support/room.ts";
import { FixtureWorkroom } from "../workroom/fixture-workroom.tsx";

async function mount(): Promise<void> {
  await page.viewport(1600, 1000);
  const { room } = createTestRoom({ cutSeq: 3 });
  render(() => <FixtureWorkroom room={() => room} />);
  await expect.element(page.getByRole("textbox", { name: /Message/ })).toBeVisible();
}

it("opens the command palette with focus inside and returns it to the composer on Escape", async () => {
  await mount();
  const composer = page.getByRole("textbox", { name: /Message/ }).element() as HTMLElement;
  composer.focus();
  await userEvent.keyboard("{Control>}k{/Control}");
  const dialog = page.getByRole("dialog");
  await expect.poll(() => dialog.query()?.contains(document.activeElement)).toBe(true);
  await userEvent.keyboard("{Escape}");
  await expect.poll(() => document.activeElement).toBe(composer);
});

it("resizes the inspector from the keyboard between collapsed and 320..max, keeping focus", async () => {
  await mount();
  const splitter = page.getByRole("separator", { name: "Resize inspector" }).element() as HTMLElement;
  const pane = splitter.nextElementSibling as HTMLElement;
  const width = (): number => Number(splitter.getAttribute("aria-valuenow"));
  const max = Number(splitter.getAttribute("aria-valuemax"));
  const press = async (key: string): Promise<void> => {
    await userEvent.keyboard(`{${key}}`);
    flush();
    expect(width() === 0 || (width() >= 320 && width() <= max)).toBe(true);
  };
  splitter.focus();
  for (let i = 0; i < 12 && width() < max; i += 1) await press("ArrowLeft");
  expect(width()).toBe(max);
  for (let i = 0; i < 24 && width() > 0; i += 1) await press("ArrowRight");
  expect(width()).toBe(0);
  expect(pane.inert).toBe(true);
  await press("ArrowLeft");
  expect(width()).toBe(320);
  expect(pane.inert).toBe(false);
  expect(document.activeElement).toBe(splitter);
});
