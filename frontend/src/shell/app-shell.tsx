import type { JSX } from "@solidjs/web";
import { createSignal, onSettled, untrack } from "solid-js";
import { fetchBoard, fetchFleet, fetchInbox } from "../lib/portal-api.ts";
import { CommandPalette } from "./command-palette.tsx";
import { LeftRail, type ActiveWorkroom } from "./left-rail.tsx";
import { ShellContext, createShellState } from "./shell-state.ts";
import type { SessionUser } from "../lib/wire-schemas.ts";

export function AppShell(props: {
  readonly user: SessionUser;
  readonly children?: JSX.Element;
  /** Skip live rail hydration in deterministic fixture/perf/story harnesses. */
  readonly hydrate?: boolean;
  readonly onlineCount?: number | null;
  readonly inboxCount?: number | null;
  readonly workrooms?: readonly ActiveWorkroom[];
}): JSX.Element {
  const shell = createShellState();
  const [onlineCount, setOnlineCount] = createSignal<number | null>(untrack(() => props.onlineCount ?? null));
  const [inboxCount, setInboxCount] = createSignal<number | null>(untrack(() => props.inboxCount ?? null));
  const [workrooms, setWorkrooms] = createSignal<readonly ActiveWorkroom[]>(untrack(() => props.workrooms ?? []));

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
    const controller = new AbortController();
    if (props.hydrate === true) {
      void fetchBoard({}, controller.signal).then((res) => {
        if (res.ok) {
          setWorkrooms(
            res.data.workrooms.slice(0, 8).map((w) => ({
              id: w.id,
              title: `${w.reference} · ${w.title}`,
              harness: w.harness,
              state: w.state,
            })),
          );
        }
      });
      void fetchInbox(controller.signal).then((res) => {
        if (res.ok) setInboxCount(res.data.counts.total);
      });
      void fetchFleet(controller.signal).then((res) => {
        if (res.ok) setOnlineCount(res.data.instances.filter((i) => i.online).length);
      });
    }
    return () => {
      controller.abort();
      window.removeEventListener("keydown", onKey);
    };
  });
  return (
    <ShellContext value={shell}>
      <div class="flex h-dvh w-full overflow-hidden bg-canvas obsidian-grain text-on-surface">
        <LeftRail
          userName={props.user.display_name}
          onlineCount={onlineCount()}
          inboxCount={inboxCount()}
          workrooms={workrooms()}
          paletteTrigger={<CommandPalette workrooms={workrooms()} liveLookup={props.hydrate === true} />}
        />
        {props.children}
      </div>
    </ShellContext>
  );
}
