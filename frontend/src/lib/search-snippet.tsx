import type { JSX } from "@solidjs/web";
import { For } from "solid-js";
import { segmentText } from "./search-spans.ts";

export function SearchSnippet(props: { readonly text: string; readonly spans: readonly (readonly [number, number])[] }): JSX.Element {
  return (
    <span class="search-snippet">
      <For each={segmentText(props.text, props.spans)}>
        {(segment) => (segment.match ? <mark class="rounded-xs bg-primary/20 text-on-surface">{segment.text}</mark> : <>{segment.text}</>)}
      </For>
    </span>
  );
}
