import type { JSX } from "@solidjs/web";

/** Routes whose product surfaces arrive with Goal 0016 render an explicit notice. */
export function SurfaceUnavailable(props: { readonly title: string }): JSX.Element {
  return (
    <main class="flex min-w-0 flex-1 flex-col bg-surface/60">
      <header class="frosted-md flex min-h-[52px] items-center border-b border-hairline bg-surface/80 px-xl">
        <h1 class="text-title-md">{props.title}</h1>
      </header>
      <div class="flex flex-1 items-center justify-center p-xl">
        <p class="max-w-[420px] text-center text-body-sm text-ink-secondary">This surface is not part of this build yet.</p>
      </div>
    </main>
  );
}
