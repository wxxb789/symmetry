import type { JSX } from "@solidjs/web";
import { useLocation } from "@solidjs/router";
import { createEffect, createSignal, onSettled, untrack } from "solid-js";
import { connectFleetPresence } from "../lib/fleet-presence.ts";
import { fetchBoard, fetchFleet, fetchInbox } from "../lib/portal-api.ts";
import { CommandPalette } from "./command-palette.tsx";
import { LeftRail, type ActiveWorkroom } from "./left-rail.tsx";
import { ShellContext, createShellState } from "./shell-state.ts";
import type { SessionUser } from "../lib/wire-schemas.ts";

const REFRESH_DEBOUNCE_MS = 250;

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
  const location = useLocation();
  const [onlineCount, setOnlineCount] = createSignal<number | null>(untrack(() => props.onlineCount ?? null));
  const [inboxCount, setInboxCount] = createSignal<number | null>(untrack(() => props.inboxCount ?? null));
  const [workrooms, setWorkrooms] = createSignal<readonly ActiveWorkroom[]>(untrack(() => props.workrooms ?? []));
  const [teamId, setTeamId] = createSignal<string | null>(null);
  let fleetOnlineFallback: number | null = untrack(() => props.onlineCount ?? null);
  let refreshTimer: number | undefined;
  let refreshController: AbortController | null = null;

  const refreshNavigationSummary = (): void => {
    refreshController?.abort();
    const controller = new AbortController();
    refreshController = controller;
    void fetchBoard({}, controller.signal).then((res) => {
      if (controller.signal.aborted || !res.ok) return;
      setWorkrooms(
        res.data.workrooms.slice(0, 8).map((w) => ({
          id: w.id,
          title: `${w.reference} · ${w.title}`,
          harness: w.harness,
          state: w.state,
        })),
      );
    });
    void fetchInbox(controller.signal).then((res) => {
      if (controller.signal.aborted || !res.ok) return;
      setInboxCount(res.data.counts.total);
    });
  };

  const scheduleNavigationRefresh = (): void => {
    window.clearTimeout(refreshTimer);
    refreshTimer = window.setTimeout(() => {
      refreshTimer = undefined;
      refreshNavigationSummary();
    }, REFRESH_DEBOUNCE_MS);
  };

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
    const onFocus = (): void => {
      if (props.hydrate === true) scheduleNavigationRefresh();
    };
    const onVisibilityChange = (): void => {
      if (props.hydrate === true && document.visibilityState === "visible") scheduleNavigationRefresh();
    };
    window.addEventListener("focus", onFocus);
    document.addEventListener("visibilitychange", onVisibilityChange);
    const controller = new AbortController();
    if (props.hydrate === true) {
      refreshNavigationSummary();
      void fetchFleet(controller.signal).then((res) => {
        if (controller.signal.aborted || !res.ok) return;
        fleetOnlineFallback = res.data.instances.filter((i) => i.online).length;
        setOnlineCount(fleetOnlineFallback);
        if (typeof res.data.team_id === "string" && res.data.team_id !== "") setTeamId(res.data.team_id);
      });
    }
    return () => {
      window.clearTimeout(refreshTimer);
      refreshController?.abort();
      controller.abort();
      window.removeEventListener("keydown", onKey);
      window.removeEventListener("focus", onFocus);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  });

  createEffect(
    () => (props.hydrate === true ? teamId() : null),
    (activeTeamId) => {
      if (activeTeamId === null) return;
      const handle = connectFleetPresence(activeTeamId, {
        onOnlineIds: (ids) => setOnlineCount(ids.size),
        onStatus: (status) => {
          if (status === "disconnected") setOnlineCount(fleetOnlineFallback);
        },
      });
      return () => handle.dispose();
    },
  );

  let lastPathname = untrack(() => location.pathname);
  createEffect(
    () => (props.hydrate === true ? location.pathname : null),
    (pathname) => {
      if (pathname === null || pathname === lastPathname) return;
      lastPathname = pathname;
      scheduleNavigationRefresh();
    },
  );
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
