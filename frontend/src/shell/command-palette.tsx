import type { JSX } from "@solidjs/web";
import { useNavigate } from "@solidjs/router";
import { createEffect, createMemo, createSignal, onSettled, useContext } from "solid-js";
import type { ApiResult } from "../lib/api.ts";
import { logout } from "../lib/auth.ts";
import { fetchBoard } from "../lib/portal-api.ts";
import { CommandMenu, type CommandEntry } from "../primitives/command.tsx";
import { Dialog, DialogSurface, DialogTrigger, createDialogController } from "../primitives/dialog.tsx";
import type { ActiveWorkroom } from "./left-rail.tsx";
import { ShellContext } from "./shell-state.ts";

const ENTRIES: readonly CommandEntry[] = [
  { value: "go:inbox", label: "Go to Inbox", group: "Navigate" },
  { value: "go:workrooms", label: "Go to Workrooms", group: "Navigate" },
  { value: "go:projects", label: "Go to Projects & Tasks", group: "Navigate" },
  { value: "go:sessions", label: "Go to Sessions & Memory", group: "Navigate" },
  { value: "go:instances", label: "Go to Instances & Harness", group: "Navigate" },
  { value: "view:theme", label: "Toggle light / dark theme", group: "View" },
  { value: "view:rail", label: "Collapse or expand navigation rail", group: "View", hint: "⌘\\" },
  { value: "view:inspector", label: "Show or hide context inspector", group: "View", hint: "⌘I" },
  { value: "view:text-up", label: "Increase text size", group: "View" },
  { value: "view:text-down", label: "Decrease text size", group: "View" },
  { value: "account:logout", label: "Sign out", group: "Account" },
];

export function CommandPalette(props: {
  readonly workrooms?: readonly ActiveWorkroom[];
  readonly liveLookup?: boolean;
  readonly onLogout?: () => Promise<ApiResult<void>>;
  readonly signingOut?: boolean;
}): JSX.Element {
  const shell = useContext(ShellContext);
  const navigate = useNavigate();
  const controller = createDialogController();
  const [open, setOpen] = createSignal(false);
  const [query, setQuery] = createSignal("");
  const [remoteEntries, setRemoteEntries] = createSignal<readonly CommandEntry[]>([]);
  let localSigningOut = false;
  let returnFocus: HTMLElement | null = null;

  // P2-06: Debounced server-side Board/task query (`?q=...`) so older tasks by
  // reference (`SYM-...`) or title are always discoverable beyond the first 40 rows!
  createEffect(
    () => [open(), query()] as const,
    ([isOpen, rawQuery]) => {
      if (!isOpen || props.liveLookup !== true) return;
      const trimmed = rawQuery.trim();
      const ac = new AbortController();
      const runFetch = (): void => {
        void fetchBoard(trimmed === "" ? { limit: 40 } : { q: trimmed, limit: 40 }, ac.signal).then((res) => {
          if (ac.signal.aborted || !res.ok) return;
          const seen = new Set<string>();
          const items: CommandEntry[] = [];
          for (const task of res.data.tasks) {
            if (task.workroom_id === null || seen.has(task.workroom_id)) continue;
            seen.add(task.workroom_id);
            items.push({
              value: `room:${task.workroom_id}`,
              label: `${task.reference} · ${task.title}`,
              group: "Tasks & Workrooms",
              hint: task.state,
            });
          }
          for (const room of res.data.workrooms) {
            if (seen.has(room.id)) continue;
            seen.add(room.id);
            items.push({
              value: `room:${room.id}`,
              label: `${room.reference} · ${room.title}`,
              group: "Tasks & Workrooms",
              hint: room.harness,
            });
          }
          setRemoteEntries(items);
        });
      };
      if (trimmed === "") {
        runFetch();
        return () => ac.abort();
      }
      const timer = window.setTimeout(runFetch, 160);
      return () => {
        window.clearTimeout(timer);
        ac.abort();
      };
    },
  );

  const entries = createMemo<readonly CommandEntry[]>(() => {
    const base = [...ENTRIES];
    if (remoteEntries().length > 0) return [...base, ...remoteEntries()];
    return [
      ...base,
      ...(props.workrooms ?? []).map((room) => ({
        value: `room:${room.id}`,
        label: room.title,
        group: "Workrooms",
        hint: room.harness,
      })),
    ];
  });

  const onKey = (event: KeyboardEvent): void => {
    if (!(event.metaKey || event.ctrlKey) || event.key.toLowerCase() !== "k" || open()) return;
    event.preventDefault();
    returnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setOpen(true);
  };
  onSettled(() => {
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  const run = (value: string): void => {
    setOpen(false);
    if (value.startsWith("go:")) navigate(`/portal/${value.slice(3)}`);
    else if (value.startsWith("room:")) navigate(`/portal/workrooms/${encodeURIComponent(value.slice(5))}`);
    else if (value === "view:theme") shell.toggleTheme();
    else if (value === "view:rail") shell.toggleRail();
    else if (value === "view:inspector") shell.setInspectorOpen(!shell.inspectorOpen());
    else if (value === "view:text-up") shell.stepTextScale(0.05);
    else if (value === "view:text-down") shell.stepTextScale(-0.05);
    else if (value === "account:logout") {
      if (props.signingOut === true || localSigningOut) return;
      localSigningOut = true;
      void Promise.resolve((props.onLogout ?? logout)()).then(
        (result) => {
          if (!result.ok) localSigningOut = false;
        },
        () => {
          localSigningOut = false;
        },
      );
    }
  };

  return (
    <Dialog
      controller={controller}
      open={open()}
      onOpenChange={(next: boolean) => {
        if (next && returnFocus === null) returnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
        setOpen(next);
      }}
      onOpenChangeComplete={(next: boolean) => {
        if (next) return;
        const target = returnFocus;
        returnFocus = null;
        if (target?.isConnected === true) target.focus();
      }}
    >
      <DialogTrigger class="inline-flex h-6 items-center rounded-xs border border-hairline bg-surface px-xs font-mono text-mono-xs tabular-nums text-ink-secondary transition-colors duration-spring ease-spring hover:text-on-rail">
        <span class="sr-only">Open command palette</span>
        <kbd aria-hidden="true">⌘K</kbd>
      </DialogTrigger>
      <DialogSurface title="Command palette" hideTitle initialFocus="input">
        <CommandMenu entries={entries()} onRun={run} onQueryChange={setQuery} placeholder="Type a command or search…" />
      </DialogSurface>
    </Dialog>
  );
}
