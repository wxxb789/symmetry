// Three-zone desktop shell (frontend-solid2-ui-dx.md §3): frosted left rail, center
// stage, and (on workroom routes) the resizable right inspector. 100dvh, no outer
// scroll; only inner regions scroll.
import type { JSX } from "@solidjs/web";
import { onSettled } from "solid-js";
import { CommandPalette } from "./command-palette.tsx";
import { LeftRail } from "./left-rail.tsx";
import { ShellContext, createShellState } from "./shell-state.ts";
import type { SessionUser } from "../lib/wire-schemas.ts";

export function AppShell(props: { readonly user: SessionUser; readonly children?: JSX.Element }): JSX.Element {
  const shell = createShellState();
  const onKey = (event: KeyboardEvent): void => {
    if (!(event.metaKey || event.ctrlKey)) return;
    if (event.key === "\\") {
      event.preventDefault();
      shell.toggleRail();
    } else if (event.key.toLowerCase() === "i" && !event.shiftKey && !event.altKey) {
      event.preventDefault();
      shell.setInspectorOpen(!shell.inspectorOpen());
    }
  };
  onSettled(() => {
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });
  return (
    <ShellContext value={shell}>
      <div class="flex h-dvh w-full overflow-hidden bg-canvas obsidian-grain text-on-surface">
        <LeftRail userName={props.user.display_name} onlineCount={null} workrooms={[]} paletteTrigger={<CommandPalette />} />
        {props.children}
      </div>
    </ShellContext>
  );
}
