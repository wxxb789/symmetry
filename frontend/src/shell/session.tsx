// Authenticated layout gate: resolves the cookie session before rendering the shell
// and sends unauthenticated readers to the sign-in page with a safe return path.
import type { JSX } from "@solidjs/web";
import { useLocation, useNavigate } from "@solidjs/router";
import { createContext, createSignal, onSettled, Show } from "solid-js";
import { loadSession } from "../lib/auth.ts";
import type { SessionUser } from "../lib/wire-schemas.ts";

export const SessionContext = createContext<SessionUser>();

type GateState = { readonly status: "loading" } | { readonly status: "ready"; readonly user: SessionUser } | { readonly status: "error"; readonly message: string };

export function SessionGate(props: { readonly children: (user: SessionUser) => JSX.Element }): JSX.Element {
  const navigate = useNavigate();
  const location = useLocation();
  const [state, setState] = createSignal<GateState>({ status: "loading" });

  onSettled(() => {
    const controller = new AbortController();
    void loadSession(controller.signal).then((result) => {
      if (controller.signal.aborted) return;
      if (result.ok) setState({ status: "ready", user: result.data });
      else if (result.error.kind === "http" && result.error.status === 401) {
        navigate(`/portal/login?return_to=${encodeURIComponent(location.pathname)}`, { replace: true });
      } else setState({ status: "error", message: result.error.kind === "network" ? "Control is unreachable." : "The session could not be verified." });
    });
    return () => controller.abort();
  });

  return (
    <Show
      when={(() => {
        const current = state();
        return current.status === "ready" ? current.user : undefined;
      })()}
      fallback={
        <main class="flex h-dvh items-center justify-center bg-canvas obsidian-grain text-on-surface">
          <p role="status" class="text-body-sm text-ink-secondary">
            {(() => {
              const current = state();
              return current.status === "error" ? current.message : "Verifying your session…";
            })()}
          </p>
        </main>
      }
    >
      {(user) => <SessionContext value={user()}>{props.children(user())}</SessionContext>}
    </Show>
  );
}
