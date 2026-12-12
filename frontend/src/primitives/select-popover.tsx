import type { JSX } from "@solidjs/web";
import { createSignal, For, Show } from "solid-js";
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
        role="combobox"
        aria-label={props.ariaLabel}
        aria-expanded={open() ? "true" : "false"}
        aria-haspopup="listbox"
        data-value={props.value}
        class={[triggerClass(), props.class]}
      >
        <span class="truncate">{displayLabel()}</span>
        <Icon name="chevron" size={11} class="shrink-0 opacity-75" />
      </PopoverTrigger>
      <PopoverSurface align={props.align ?? "start"} class="min-w-40 p-xs">
        <div role="listbox" aria-label={props.ariaLabel} class="flex max-h-64 flex-col gap-0.5 overflow-y-auto">
          <Show when={props.includeClear !== false}>
            <button
              type="button"
              role="option"
              aria-selected={props.value === "" ? "true" : "false"}
              class={[
                "flex h-7 w-full items-center justify-between gap-sm rounded-xs px-sm text-left text-label-sm transition-colors duration-spring ease-spring hover:bg-surface",
                props.value === "" ? "bg-surface font-medium text-on-surface" : "text-ink-secondary",
              ]}
              onClick={() => {
                props.onChange("");
                setOpen(false);
              }}
            >
              <span class="truncate">{props.clearLabel ?? `All ${props.placeholder.toLowerCase()}s`}</span>
              <Show when={props.value === ""}>
                <Icon name="check" size={13} class="shrink-0 text-primary" />
              </Show>
            </button>
          </Show>
          <For each={props.options}>
            {(option) => {
              const isSelected = (): boolean => props.value === option.value;
              return (
                <button
                  type="button"
                  role="option"
                  aria-selected={isSelected() ? "true" : "false"}
                  class={[
                    "flex h-7 w-full items-center justify-between gap-sm rounded-xs px-sm text-left text-label-sm transition-colors duration-spring ease-spring hover:bg-surface",
                    isSelected() ? "bg-surface font-medium text-on-surface" : "text-ink-secondary hover:text-on-surface",
                  ]}
                  onClick={() => {
                    props.onChange(option.value);
                    setOpen(false);
                  }}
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
