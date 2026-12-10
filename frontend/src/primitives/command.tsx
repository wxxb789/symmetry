import type { JSX } from "@solidjs/web";
import { For } from "solid-js";
import { Command, CommandEmpty, CommandGroup, CommandGroupLabel, CommandInput, CommandItem, CommandList } from "@ui-sdk/solid/command";

export interface CommandEntry {
  readonly value: string;
  readonly label: string;
  readonly group: string;
  readonly hint?: string;
}

/** Filterable command list (the body of the ⌘K palette). */
export function CommandMenu(props: {
  readonly entries: readonly CommandEntry[];
  readonly onRun: (value: string) => void;
  readonly placeholder: string;
  readonly onQueryChange?: (query: string) => void;
}): JSX.Element {
  const groups = (): string[] => [...new Set(props.entries.map((entry) => entry.group))];
  return (
    <Command
      class="sym-command"
      onAction={(value: string) => props.onRun(value)}
      {...(props.onQueryChange === undefined ? {} : { onQueryChange: (q: string) => props.onQueryChange?.(q) })}
    >
      <CommandInput class="sym-command-input" aria-label="Search commands" placeholder={props.placeholder} />
      <CommandEmpty class="sym-command-empty">No matching commands.</CommandEmpty>
      <CommandList class="sym-command-list">
        <For each={groups()}>
          {(group) => (
            <CommandGroup class="sym-command-group">
              <CommandGroupLabel class="sym-command-group-label">{group}</CommandGroupLabel>
              <For each={props.entries.filter((entry) => entry.group === group)}>
                {(entry) => (
                  <CommandItem class="sym-command-item" value={entry.value}>
                    <span>{entry.label}</span>
                    {entry.hint === undefined ? null : <kbd class="sym-kbd">{entry.hint}</kbd>}
                  </CommandItem>
                )}
              </For>
            </CommandGroup>
          )}
        </For>
      </CommandList>
    </Command>
  );
}
