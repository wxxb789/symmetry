import type { JSX } from "@solidjs/web";
import { useLocation } from "@solidjs/router";
import { createEffect, createSignal, onSettled, untrack } from "solid-js";
import type { ApiResult } from "../lib/api.ts";
import { logout } from "../lib/auth.ts";
import { connectFleetPresence } from "../lib/fleet-presence.ts";
import { fetchBoard, fetchFleet, fetchInbox, formatApiError } from "../lib/portal-api.ts";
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
  readonly onLogout?: () => Promise<ApiResult<void>>;
}): JSX.Element {
  const shell = createShellState();
  const location = useLocation();
  const [onlineCount, setOnlineCount] = createSignal<number | null>(untrack(() => props.onlineCount ?? null));
  const [inboxCount, setInboxCount] = createSignal<number | null>(untrack(() => props.inboxCount ?? null));
  const [workrooms, setWorkrooms] = createSignal<readonly ActiveWorkroom[]>(untrack(() => props.workrooms ?? []));
  const [teamId, setTeamId] = createSignal<string | null>(null);
  const [presenceEpoch, setPresenceEpoch] = createSignal(0);
  const [signingOut, setSigningOut] = createSignal(false);
  const [logoutError, setLogoutError] = createSignal<string | null>(null);
  let fleetOnlineFallback: number | null = untrack(() => props.onlineCount ?? null);
  let presenceLive = false;
  let presenceDisconnected = false;
  let refreshTimer: number | undefined;
  let refreshController: AbortController | null = null;

  const handleLogout = async (): Promise<ApiResult<void>> => {
    if (signingOut()) return { ok: false, error: { kind: "aborted" } };
    setSigningOut(true);
    setLogoutError(null);
    const result = await (props.onLogout ?? logout)();
    if (!result.ok) {
      setSigningOut(false);
      setLogoutError(formatApiError(result.error, "Sign-out failed"));
    }
    return result;
  };

  const refreshFleetFallback = (signal: AbortSignal): void => {
    void fetchFleet(signal).then((res) => {
      if (signal.aborted || !res.ok) return;
      fleetOnlineFallback = res.data.instances.filter((i) => i.online).length;
      if (!presenceLive) setOnlineCount(fleetOnlineFallback);
      if (typeof res.data.team_id === "string" && res.data.team_id !== "") setTeamId(res.data.team_id);
    });
  };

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
    refreshFleetFallback(controller.signal);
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
    const retryDisconnectedPresence = (): void => {
      if (props.hydrate === true && presenceDisconnected && teamId() !== null) {
        presenceDisconnected = false;
        setPresenceEpoch((epoch) => epoch + 1);
      }
    };
    const onFocus = (): void => {
      if (props.hydrate === true) {
        scheduleNavigationRefresh();
        retryDisconnectedPresence();
      }
    };
    const onVisibilityChange = (): void => {
      if (props.hydrate === true && document.visibilityState === "visible") {
        scheduleNavigationRefresh();
        retryDisconnectedPresence();
      }
    };
    window.addEventListener("focus", onFocus);
    document.addEventListener("visibilitychange", onVisibilityChange);
    if (props.hydrate === true) {
      refreshNavigationSummary();
    }
    return () => {
      window.clearTimeout(refreshTimer);
      refreshController?.abort();
      window.removeEventListener("keydown", onKey);
      window.removeEventListener("focus", onFocus);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  });

  createEffect(
    () => (props.hydrate === true ? [teamId(), presenceEpoch()] as const : null),
    (target) => {
      const activeTeamId = target?.[0] ?? null;
      if (activeTeamId === null) return;
      presenceDisconnected = false;
      const handle = connectFleetPresence(activeTeamId, {
        onOnlineIds: (ids) => {
          presenceLive = true;
          presenceDisconnected = false;
          setOnlineCount(ids.size);
        },
        onStatus: (status) => {
          if (status === "disconnected") {
            presenceLive = false;
            presenceDisconnected = true;
            setOnlineCount(fleetOnlineFallback);
            scheduleNavigationRefresh();
          }
        },
      });
      return () => {
        presenceLive = false;
        handle.dispose();
      };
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
          signingOut={signingOut()}
          logoutError={logoutError()}
          onLogout={handleLogout}
          paletteTrigger={
            <CommandPalette
              workrooms={workrooms()}
              liveLookup={props.hydrate === true}
              signingOut={signingOut()}
              onLogout={handleLogout}
            />
          }
        />
        {props.children}
      </div>
    </ShellContext>
  );
}
