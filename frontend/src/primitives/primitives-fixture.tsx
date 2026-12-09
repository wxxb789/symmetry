// Step 1A fixture (frontend-solid2-ui-dx.md §2): one focus-trapped Dialog and one
// dismissible Popover with <Show>/<For> state, rendered identically by the Vite app's
// browser tests and by Storybook. The theme toggle writes `<html data-theme>`, which
// open top-layer content must follow without a remount.
import type { JSX } from "@solidjs/web";
import { createSignal, For, Show } from "solid-js";
import { Dialog, DialogClose, DialogSurface, DialogTrigger } from "./dialog.tsx";
import { Popover, PopoverClose, PopoverDescription, PopoverSurface, PopoverTitle, PopoverTrigger } from "./popover.tsx";
import { applyTheme, readTheme } from "../shell/theme.ts";

const BUTTON = "min-h-9 rounded-sm bg-surface-float px-md text-label-sm text-on-surface milled-bevel hover:text-primary transition-colors duration-spring ease-spring";

export function PrimitivesFixture(): JSX.Element {
  const [items, setItems] = createSignal<readonly string[]>(["Plan", "Diff"]);
  const [theme, setTheme] = createSignal(readTheme());
  return (
    <div class="flex min-h-dvh items-start gap-sm bg-canvas p-lg text-on-surface obsidian-grain">
      <button
        type="button"
        class={BUTTON}
        data-testid="theme-toggle"
        onClick={() => {
          const next = theme() === "dark" ? "light" : "dark";
          applyTheme(next);
          setTheme(next);
        }}
      >
        Theme: {theme()}
      </button>
      <Dialog>
        <DialogTrigger class={BUTTON}>Open dialog</DialogTrigger>
        <DialogSurface title="Inspector sections" description="Sections stay in sync with the workroom.">
          <ul data-testid="dialog-items">
            <For each={items()}>{(item) => <li>{item}</li>}</For>
          </ul>
          <Show when={items().length > 2}>
            <p data-testid="dialog-extra">Extra sections are visible.</p>
          </Show>
          <div class="flex gap-sm">
            <button type="button" class={BUTTON} onClick={() => setItems((list) => [...list, `Section ${String(list.length + 1)}`])}>
              Add section
            </button>
            <DialogClose class={BUTTON}>Done</DialogClose>
          </div>
        </DialogSurface>
      </Dialog>
      <Popover>
        <PopoverTrigger class={BUTTON}>Citation</PopoverTrigger>
        <PopoverSurface>
          <PopoverTitle class="sym-dialog-title">SYM-118 #t24</PopoverTitle>
          <PopoverDescription class="sym-dialog-description">3 source sessions verified.</PopoverDescription>
          <PopoverClose class={BUTTON}>Close</PopoverClose>
        </PopoverSurface>
      </Popover>
    </div>
  );
}
