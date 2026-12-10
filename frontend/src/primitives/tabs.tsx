import type { JSX } from "@solidjs/web";
import { For } from "solid-js";
import { Tabs, TabsIndicator, TabsList, TabsPanel, TabsTab } from "@ui-sdk/solid/tabs";
import { SegmentedControl, SegmentedControlIndicator, SegmentedControlItem } from "@ui-sdk/solid/segmented-control";

export { Tabs, TabsPanel };

export interface TabItem<T extends string> {
  readonly value: T;
  readonly label: string;
}

/** Underlined tab strip whose indicator slides between tabs (object constancy, spring easing). */
export function UnderlineTabList<T extends string>(props: { readonly label: string; readonly items: readonly TabItem<T>[]; readonly class?: JSX.ClassValue }): JSX.Element {
  return (
    <TabsList class={["sym-tablist", props.class]} aria-label={props.label}>
      <For each={props.items} keyed={(item) => item.value}>
        {(item) => (
          <TabsTab class="sym-tab" value={item().value}>
            {item().label}
          </TabsTab>
        )}
      </For>
      <TabsIndicator class="sym-tab-indicator" />
    </TabsList>
  );
}

/** Recessed segmented control (Focused | Trace | Skim lens). */
export function Segmented<T extends string>(props: {
  readonly label: string;
  readonly items: readonly TabItem<T>[];
  readonly value: T;
  readonly onChange: (value: T) => void;
}): JSX.Element {
  return (
    <SegmentedControl
      class="sym-segmented"
      aria-label={props.label}
      value={props.value}
      onValueChange={(next: T | null) => {
        if (next !== null) props.onChange(next);
      }}
    >
      <SegmentedControlIndicator class="sym-segmented-indicator" />
      <For each={props.items}>{(item) => <SegmentedControlItem class="sym-segment" value={item.value}>{item.label}</SegmentedControlItem>}</For>
    </SegmentedControl>
  );
}
