import type { JSX } from "@solidjs/web";
import { useNavigate, useSearchParams } from "@solidjs/router";
import { createSignal, onSettled, Show } from "solid-js";
import { completeLogin, startLogin } from "../lib/auth.ts";
import { BrandGlyph } from "./icons.tsx";

function Frame(props: { readonly children: JSX.Element }): JSX.Element {
  return (
    <main class="flex h-dvh items-center justify-center bg-canvas obsidian-grain p-lg text-on-surface">
      <section class="frosted-xl flex w-full max-w-[380px] flex-col gap-lg rounded-md bg-surface-float/90 p-xl milled-bevel dual-shadow" aria-labelledby="login-title">
        <div class="flex items-center gap-sm">
          <div class="flex size-6 items-center justify-center rounded-xs bg-surface milled-bevel">
            <BrandGlyph />
          </div>
          <h1 id="login-title" class="text-title-md">
            Symmetry
          </h1>
        </div>
        {props.children}
      </section>
    </main>
  );
}

export function LoginPage(): JSX.Element {
  const [search] = useSearchParams();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal<string | null>(null);
  const signIn = async (): Promise<void> => {
    setBusy(true);
    setError(null);
    const returnTo = typeof search["return_to"] === "string" ? search["return_to"] : null;
    const failure = await startLogin(returnTo);
    if (failure.kind === "aborted") return;
    setBusy(false);
    setError(failure.kind === "network" ? "Control is unreachable. Try again shortly." : "Sign-in could not start. Ask an administrator to check the Entra configuration.");
  };
  return (
    <Frame>
      <p class="text-body-sm text-ink-secondary">Sign in with your organization's Microsoft Entra account. Symmetry never stores a password or client secret.</p>
      <button
        type="button"
        class="inline-flex min-h-9 items-center justify-center rounded-sm bg-primary px-md text-label-sm font-semibold text-on-primary sapphire-sheen disabled:opacity-60"
        disabled={busy()}
        aria-busy={busy() ? "true" : "false"}
        onClick={() => void signIn()}
      >
        {busy() ? "Redirecting to Microsoft…" : "Sign in with Microsoft"}
      </button>
      <Show when={error()}>{(message) => <p role="alert" class="text-body-sm text-rose">{message()}</p>}</Show>
    </Frame>
  );
}

export function AuthCallbackPage(): JSX.Element {
  const navigate = useNavigate();
  const [error, setError] = createSignal<string | null>(null);
  onSettled(() => {
    // Capture, then scrub the authorization response (code, state, error) from the address bar and history.
    const search = new URLSearchParams(window.location.search);
    window.history.replaceState(window.history.state, "", window.location.pathname);
    void completeLogin(search).then((result) => {
      if (result.ok) {
        navigate(result.returnTo, { replace: true });
        return;
      }
      setError(result.error.kind === "state_mismatch" ? "This sign-in link expired or was already used." : "Sign-in failed. Start again.");
    });
  });
  return (
    <Frame>
      <Show when={error()} fallback={<p role="status" class="text-body-sm text-ink-secondary">Completing sign-in…</p>}>
        {(message) => (
          <>
            <p role="alert" class="text-body-sm text-rose">{message()}</p>
            <a class="text-label-sm text-primary underline" href="/portal/login">
              Back to sign-in
            </a>
          </>
        )}
      </Show>
    </Frame>
  );
}
