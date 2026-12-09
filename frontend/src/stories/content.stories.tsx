import type { Meta, StoryObj } from "storybook-solidjs-vite";
import { HOSTILE_MARKDOWN, HOSTILE_SNIPPET } from "../lib/hostile-fixture.ts";
import { Markdown } from "../lib/safe-markdown.tsx";
import { SearchSnippet } from "../lib/search-snippet.tsx";

// Untrusted-content boundary (frontend-solid2-ui-dx.md §1.1): the hostile fixture must
// render as inert text with only allowlisted links.
function HostileContent() {
  return (
    <main class="mx-auto max-w-[680px] p-2xl text-on-surface">
      <h1 class="mb-md text-title-md">Hostile content</h1>
      <Markdown source={HOSTILE_MARKDOWN} blockKey="story-hostile" />
      <SearchSnippet text={HOSTILE_SNIPPET.text} spans={HOSTILE_SNIPPET.spans} />
    </main>
  );
}

const meta = {
  title: "Content/Hostile fixture",
  component: HostileContent,
} satisfies Meta<typeof HostileContent>;

export default meta;
export const Inert: StoryObj<typeof meta> = {};
