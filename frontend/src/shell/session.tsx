import type { JSX } from "@solidjs/web";
import { useLocation, useNavigate } from "@solidjs/router";
import { createContext, createSignal, onSettled, Show } from "solid-js";
import { onGroupRevalidationRequired, setCsrfToken } from "../lib/api.ts";
import { isSessionInvalidError, loadSession } from "../lib/auth.ts";
import { disconnectSharedPortalSocket } from "../lib/workroom-socket.ts";
import type { SessionUser } from "../lib/contract.ts";

export const SessionContext = createContext<SessionUser>();

type GateState = { readonly status: "loading" } | { readonly status: "ready"; readonly user: SessionUser } | { readonly status: "error"; readonly message: string };

export function SessionGate(props: { readonly children: (user: SessionUser) => JSX.Element }): JSX.Element {
  const navigate = useNavigate();
  const location = useLocation();
  const [state, setState] = createSignal<GateState>({ status: "loading" });
  const readyUser = (): SessionUser | undefined => {
    const current = state();
    return current.status === "ready" ? current.user : undefined;
  };
  const statusText = (): string => {
    const current = state();
    return current.status === "error" ? current.message : "Verifying your session…";
  };

  onSettled(() => {
    const controller = new AbortController();
    let redirected = false;
    const redirectToLogin = (): void => {
      if (redirected) return;
      redirected = true;
      setCsrfToken(null);
      disconnectSharedPortalSocket();
      const returnTo = `${location.pathname}${location.search}`;
      navigate(`/portal/login?return_to=${encodeURIComponent(returnTo)}`, { replace: true });
    };
    const unsubscribeRevalidation = onGroupRevalidationRequired(redirectToLogin);
    void loadSession(controller.signal).then((result) => {
      if (controller.signal.aborted) return;
      if (result.ok) setState({ status: "ready", user: result.data });
      else if (isSessionInvalidError(result.error)) {
        redirectToLogin();
      } else setState({ status: "error", message: result.error.kind === "network" ? "Control is unreachable." : "The session could not be verified." });
    });
    return () => {
      unsubscribeRevalidation();
      controller.abort();
    };
  });

  return (
    <Show
      when={readyUser()}
      keyed
      fallback={
        <main class="flex h-dvh items-center justify-center bg-canvas obsidian-grain text-on-surface">
          <p role="status" class="text-body-sm text-ink-secondary">
            {statusText()}
          </p>
        </main>
      }
    >
      {(user) => <SessionContext value={user}>{props.children(user)}</SessionContext>}
    </Show>
  );
}
