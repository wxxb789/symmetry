import type { JSX } from "@solidjs/web";
import { createSignal, For, Show, useContext } from "solid-js";
import type { ApiResult } from "../lib/api.ts";
import { logout } from "../lib/auth.ts";
import type { BoardResponse } from "../lib/contract.ts";
import { Popover, PopoverSurface, PopoverTrigger, createPopoverController } from "../primitives/popover.tsx";
import { BrandGlyph, Icon, type IconName } from "./icons.tsx";
import { ShellContext } from "./shell-state.ts";

type Harness = BoardResponse["workrooms"][number]["harness"];

export interface ActiveWorkroom {
  readonly id: string;
  readonly title: string;
  readonly harness: Harness;
  readonly state: "streaming" | "idle" | "attention";
}

const NAV: readonly { readonly href: string; readonly label: string; readonly icon: IconName }[] = [
  { href: "/portal/inbox", label: "Inbox", icon: "inbox" },
  { href: "/portal/workrooms", label: "Workrooms", icon: "terminal" },
  { href: "/portal/projects", label: "Projects & Tasks", icon: "layers" },
  { href: "/portal/sessions", label: "Sessions & Memory", icon: "history" },
  { href: "/portal/instances", label: "Instances & Harness", icon: "server" },
];

const DOT: Record<ActiveWorkroom["state"], string> = {
  streaming: "bg-primary jewel-sapphire breathe-pulse",
  idle: "bg-emerald",
  attention: "bg-amber jewel-amber",
};

export function LeftRail(props: {
  readonly userName: string;
  readonly onlineCount: number | null;
  readonly inboxCount?: number | null;
  readonly workrooms: readonly ActiveWorkroom[];
  readonly paletteTrigger: JSX.Element;
  readonly onLogout?: () => Promise<ApiResult<void>>;
  readonly signingOut?: boolean;
}): JSX.Element {
  const shell = useContext(ShellContext);
  const [accountOpen, setAccountOpen] = createSignal(false);
  const accountPopover = createPopoverController();
  const collapsed = (): boolean => shell.railCollapsed();
  const signingOut = (): boolean => props.signingOut === true;
  const handleSignOut = (): void => {
    if (signingOut()) return;
    setAccountOpen(false);
    void (props.onLogout ?? logout)();
  };
  return (
    <aside
      aria-label="Primary navigation"
      class={[
        "frosted-xl flex h-full shrink-0 select-none flex-col justify-between border-r border-hairline bg-rail/80 transition-[width] duration-spring ease-spring",
        collapsed() ? "w-[52px]" : "w-[224px]",
      ]}
    >
      <div class="min-h-0 overflow-y-auto overflow-x-hidden">
        <div class={["flex items-start justify-between gap-sm pb-md pt-lg", collapsed() ? "px-sm" : "px-lg"]}>
          <Show when={!collapsed()}>
            <div class="flex flex-col gap-xs">
              <div class="flex items-center gap-sm">
                <div class="flex size-6 items-center justify-center rounded-xs bg-surface-float milled-bevel">
                  <BrandGlyph />
                </div>
                <span class="text-title-md text-on-rail">Symmetry</span>
              </div>
              <div class="flex items-center gap-xs pl-xs">
                <span class={["size-1.5 shrink-0 rounded-full", props.onlineCount === null ? "bg-ink-muted" : "bg-emerald jewel-emerald breathe-pulse"]} aria-hidden="true" />
                <span class="text-label-sm tabular-nums text-ink-secondary">
                  {props.onlineCount === null ? "Core · connecting" : `Core · ${String(props.onlineCount)} online`}
                </span>
              </div>
            </div>
          </Show>
          <button
            type="button"
            aria-label={collapsed() ? "Expand navigation rail" : "Collapse navigation rail"}
            aria-keyshortcuts="Meta+Backslash Control+Backslash"
            aria-expanded={collapsed() ? "false" : "true"}
            class="inline-flex size-6 shrink-0 items-center justify-center rounded-xs text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface-float hover:text-on-rail"
            onClick={() => shell.toggleRail()}
          >
            <Icon name="dock" size={15} />
          </button>
        </div>

        <nav aria-label="Workspace sections" class="flex flex-col gap-xs p-sm">
          <For each={NAV}>
            {(item) => (
              <a
                href={item.href}
                title={collapsed() ? item.label : undefined}
                class="group flex items-center justify-between gap-sm rounded-sm border border-transparent px-sm py-xs text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface-float/60 hover:text-on-rail data-active:bg-surface-float data-active:text-on-rail data-active:milled-bevel"
              >
                <span class="flex min-w-0 items-center gap-sm">
                  <Icon name={item.icon} class="shrink-0 group-data-active:text-primary" />
                  <span class={["truncate text-label-md group-data-active:font-semibold", { "sr-only": collapsed() }]}>{item.label}</span>
                </span>
                <Show when={!collapsed() && item.href === "/portal/inbox" && (props.inboxCount ?? 0) > 0}>
                  <span class="rounded-xs bg-surface-float px-xs font-mono text-mono-xs tabular-nums text-ink-secondary milled-bevel">
                    {String(props.inboxCount ?? 0)}
                  </span>
                </Show>
              </a>
            )}
          </For>
        </nav>

        <Show when={!collapsed() && props.workrooms.length > 0}>
          <div class="mt-lg px-sm">
            <h2 class="px-sm pb-xs text-label-xs uppercase text-ink-secondary">Active Workrooms</h2>
            <ul class="flex flex-col gap-xs">
              <For each={props.workrooms}>
                {(room) => (
                  <li>
                    <a
                      href={`/portal/workrooms/${encodeURIComponent(room.id)}`}
                      class="group flex items-center justify-between gap-xs rounded-sm border border-transparent px-sm py-xs text-ink-secondary transition-colors duration-spring ease-spring hover:bg-surface-float/50 hover:text-on-rail data-active:bg-surface-float/80 data-active:text-on-rail data-active:milled-bevel"
                    >
                      <span class="flex min-w-0 items-center gap-sm">
                        <span class={["size-1.5 shrink-0 rounded-full", DOT[room.state]]} aria-hidden="true" />
                        <span class="truncate text-label-sm">{room.title}</span>
                      </span>
                      <span class="shrink-0 font-mono text-mono-xs tabular-nums group-data-active:text-primary">{room.harness}</span>
                    </a>
                  </li>
                )}
              </For>
            </ul>
          </div>
        </Show>
      </div>

      <footer class={["m-sm flex items-center justify-between gap-xs rounded bg-surface-float/70 p-sm milled-bevel", { "flex-col": collapsed() }]}>
        <Popover controller={accountPopover} open={accountOpen()} onOpenChange={setAccountOpen}>
          <PopoverTrigger
            aria-label={collapsed() ? `${props.userName}, account menu` : undefined}
            title={`Account menu for ${props.userName}`}
            class="flex min-w-0 flex-1 items-center gap-xs rounded-xs py-0.5 text-left transition-colors duration-spring ease-spring hover:text-primary"
          >
            <div class="flex size-6 shrink-0 items-center justify-center rounded-full border border-primary/40 bg-surface text-label-xs text-on-surface" aria-hidden="true">
              {props.userName.slice(0, 1).toUpperCase()}
            </div>
            <span class={["truncate text-label-sm text-on-rail", { "sr-only": collapsed() }]}>{props.userName}</span>
            <span class="sr-only">, account menu</span>
          </PopoverTrigger>
          <PopoverSurface side="top" align="start" class="w-48 p-sm">
            <div class="flex flex-col gap-xs">
              <p class="truncate px-xs text-label-xs text-ink-secondary">{props.userName}</p>
              <button
                type="button"
                aria-label="Sign out"
                disabled={signingOut()}
                aria-busy={signingOut() ? "true" : "false"}
                class="flex h-7 w-full items-center gap-sm rounded-xs px-xs text-label-sm text-on-surface transition-colors duration-spring ease-spring hover:bg-rose-tint hover:text-rose disabled:opacity-60"
                onClick={handleSignOut}
              >
                <Icon name="logOut" size={14} />
                <span>{signingOut() ? "Signing out…" : "Sign out"}</span>
              </button>
            </div>
          </PopoverSurface>
        </Popover>
        <div class={["flex shrink-0 items-center gap-xs", { "flex-col": collapsed() }]}>
          {props.paletteTrigger}
          <button
            type="button"
            aria-label={shell.theme() === "dark" ? "Switch to light theme" : "Switch to dark theme"}
            class="inline-flex size-6 items-center justify-center rounded-xs bg-surface text-ink-secondary milled-bevel transition-colors duration-spring ease-spring hover:text-on-rail"
            onClick={() => shell.toggleTheme()}
          >
            <Icon name={shell.theme() === "dark" ? "moon" : "sun"} size={14} />
          </button>
        </div>
      </footer>
    </aside>
  );
}
