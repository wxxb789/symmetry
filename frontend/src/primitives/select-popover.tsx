import type { JSX } from "@solidjs/web";
import { createEffect, createSignal, createUniqueId, For, onSettled, Show, untrack } from "solid-js";
import { Icon } from "../shell/icons.tsx";
import { Popover, PopoverSurface, PopoverTrigger, createPopoverController } from "./popover.tsx";

export interface FilterOption {
  readonly value: string;
  readonly label: string;
}

/**
 * Compact borderless or milled Stitch popover selector that replaces raw native `<select>` dropdowns.
 * Uses `role="combobox"` + `aria-expanded` on the trigger and `role="listbox"` / `role="option"` inside the surface.
 */
export function SelectPopover(props: {
  readonly ariaLabel: string;
  readonly placeholder: string;
  readonly value: string;
  readonly options: readonly FilterOption[];
  readonly onChange: (value: string) => void;
  readonly includeClear?: boolean;
  readonly clearLabel?: string;
  readonly variant?: "inline" | "milled" | "badge";
  readonly align?: "start" | "center" | "end";
  readonly class?: string;
}): JSX.Element {
  const controller = createPopoverController();
  const [open, setOpen] = createSignal(false);
  const [highlightedIndex, setHighlightedIndex] = createSignal(0);
  const listboxId = createUniqueId();
  let triggerEl: HTMLButtonElement | undefined;
  const optionEls: (HTMLButtonElement | undefined)[] = [];
  let rafHandle: number | undefined;

  const items = (): readonly FilterOption[] => {
    if (props.includeClear === false) return props.options;
    return [
      { value: "", label: props.clearLabel ?? `All ${props.placeholder.toLowerCase()}s` },
      ...props.options,
    ];
  };

  const selectedIndex = (): number => {
    const list = items();
    const idx = list.findIndex((item) => item.value === props.value);
    return idx >= 0 ? idx : 0;
  };

  const focusOption = (index: number): void => {
    // A key pressed before the opening frame wins over that frame's initial focus.
    if (rafHandle !== undefined) cancelAnimationFrame(rafHandle);
    rafHandle = undefined;
    const list = items();
    if (list.length === 0) return;
    const clamped = ((index % list.length) + list.length) % list.length;
    setHighlightedIndex(clamped);
    const el = optionEls[clamped];
    if (el !== undefined) {
      el.focus();
      el.scrollIntoView({ block: "nearest" });
    }
  };

  const selectOption = (value: string): void => {
    props.onChange(value);
    setOpen(false);
    queueMicrotask(() => triggerEl?.focus());
  };

  let pendingOpenTarget: "selected" | "first" | "last" | null = null;

  onSettled(() => () => {
    if (rafHandle !== undefined) {
      cancelAnimationFrame(rafHandle);
      rafHandle = undefined;
    }
  });

  createEffect(
    () => open(),
    (isOpen) => {
      if (rafHandle !== undefined) {
        cancelAnimationFrame(rafHandle);
        rafHandle = undefined;
      }
      if (!isOpen) return;
      const list = untrack(items);
      if (list.length === 0) return;
      const target = pendingOpenTarget ?? "selected";
      pendingOpenTarget = null;
      const initial = target === "first" ? 0 : target === "last" ? list.length - 1 : untrack(selectedIndex);
      setHighlightedIndex(initial);
      rafHandle = requestAnimationFrame(() => {
        rafHandle = undefined;
        focusOption(initial);
      });
    },
  );

  const onTriggerKeyDown = (event: KeyboardEvent): void => {
    if (event.key === "ArrowDown" || event.key === "ArrowUp" || event.key === "Home" || event.key === "End") {
      event.preventDefault();
      if (!open()) {
        pendingOpenTarget = event.key === "Home" ? "first" : event.key === "End" ? "last" : "selected";
        setOpen(true);
      } else {
        const delta = event.key === "ArrowDown" ? 1 : event.key === "ArrowUp" ? -1 : 0;
        if (event.key === "Home") focusOption(0);
        else if (event.key === "End") focusOption(items().length - 1);
        else focusOption(highlightedIndex() + delta);
      }
    }
  };

  const onListKeyDown = (event: KeyboardEvent): void => {
    const list = items();
    if (list.length === 0) return;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      focusOption(highlightedIndex() + 1);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      focusOption(highlightedIndex() - 1);
    } else if (event.key === "Home") {
      event.preventDefault();
      focusOption(0);
    } else if (event.key === "End") {
      event.preventDefault();
      focusOption(list.length - 1);
    } else if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      const chosen = list[highlightedIndex()];
      if (chosen !== undefined) selectOption(chosen.value);
    } else if (event.key === "Escape") {
      event.preventDefault();
      setOpen(false);
      queueMicrotask(() => triggerEl?.focus());
    } else if (event.key === "Tab") {
      setOpen(false);
    }
  };

  const selectedOption = (): FilterOption | undefined => props.options.find((opt) => opt.value === props.value);
  const displayLabel = (): string => selectedOption()?.label ?? props.placeholder;
  const active = (): boolean => props.value !== "" && props.includeClear !== false;

  const triggerClass = (): string => {
    if (props.variant === "badge") {
      return "inline-flex h-7 items-center gap-xs rounded-xs bg-surface-float px-sm font-mono text-mono-xs text-on-surface milled-bevel transition-colors duration-spring ease-spring hover:text-primary";
    }
    if (props.variant === "milled") {
      return [
        "inline-flex h-7 items-center gap-xs rounded-sm bg-surface-float px-sm text-label-sm milled-bevel transition-colors duration-spring ease-spring hover:text-on-surface",
        active() ? "text-primary" : "text-ink-secondary",
      ].join(" ");
    }
    return [
      "inline-flex h-7 items-center gap-0.5 rounded-xs px-xs text-label-sm transition-colors duration-spring ease-spring hover:text-on-surface",
      active() ? "font-medium text-primary" : "text-ink-secondary",
    ].join(" ");
  };

  return (
    <Popover controller={controller} open={open()} onOpenChange={setOpen}>
      <PopoverTrigger
        ref={triggerEl}
        role="combobox"
        aria-label={props.ariaLabel}
        aria-expanded={open() ? "true" : "false"}
        aria-haspopup="listbox"
        aria-controls={listboxId}
        aria-activedescendant={open() && items().length > 0 ? `${listboxId}-opt-${String(highlightedIndex())}` : undefined}
        data-value={props.value}
        class={[triggerClass(), props.class]}
        onKeyDown={onTriggerKeyDown}
      >
        <span class="truncate">{displayLabel()}</span>
        <Icon name="chevron" size={11} class="shrink-0 opacity-75" />
      </PopoverTrigger>
      <PopoverSurface align={props.align ?? "start"} class="min-w-40 p-xs">
        <div
          id={listboxId}
          role="listbox"
          aria-label={props.ariaLabel}
          class="flex max-h-64 flex-col gap-0.5 overflow-y-auto"
          onKeyDown={onListKeyDown}
        >
          <For each={items()}>
            {(option, index) => {
              const isSelected = (): boolean => props.value === option.value;
              const isHighlighted = (): boolean => highlightedIndex() === index();
              return (
                <button
                  ref={(el) => {
                    optionEls[index()] = el;
                  }}
                  id={`${listboxId}-opt-${String(index())}`}
                  type="button"
                  role="option"
                  aria-selected={isSelected() ? "true" : "false"}
                  tabindex={isHighlighted() ? 0 : -1}
                  class={[
                    "flex h-7 w-full items-center justify-between gap-sm rounded-xs px-sm text-left text-label-sm transition-colors duration-spring ease-spring hover:bg-surface focus:bg-surface focus:text-on-surface focus:outline-none",
                    isSelected() ? "bg-surface font-medium text-on-surface" : "text-ink-secondary hover:text-on-surface",
                  ]}
                  onMouseEnter={() => setHighlightedIndex(index())}
                  onClick={() => selectOption(option.value)}
                >
                  <span class="truncate">{option.label}</span>
                  <Show when={isSelected()}>
                    <Icon name="check" size={13} class="shrink-0 text-primary" />
                  </Show>
                </button>
              );
            }}
          </For>
        </div>
      </PopoverSurface>
    </Popover>
  );
}
