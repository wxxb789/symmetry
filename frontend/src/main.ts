import { authConfig, completeLogin, currentSession, redeemCode, startLogin } from "./api.ts";
import { codeChallengeFor, createCodeVerifier } from "./pkce.ts";

export const verifierKey = "symmetry.pkce.verifier";
export const stateKey = "symmetry.pkce.state";

const queryElement = <T extends Element>(selector: string): T | null =>
  typeof document === "undefined" ? null : document.querySelector<T>(selector);

const setStatus = (message: string, state?: "error"): void => {
  const status = queryElement<HTMLParagraphElement>("#status");
  if (!status) return;
  status.textContent = message;
  if (state) status.dataset["state"] = state;
  else delete status.dataset["state"];
};

const showSession = (email: string | undefined, expires: string): void => {
  const sessionSection = queryElement<HTMLElement>("#session");
  const sessionEmail = queryElement<HTMLElement>("#session-email");
  const sessionExpires = queryElement<HTMLElement>("#session-expires");
  if (sessionSection) sessionSection.hidden = false;
  if (sessionEmail) sessionEmail.textContent = email ?? "";
  if (sessionExpires) sessionExpires.textContent = new Date(expires).toLocaleString();
};

const beginLogin = async (): Promise<void> => {
  const verifier = createCodeVerifier();
  const challenge = await codeChallengeFor(verifier);
  const response = await startLogin(challenge, location.pathname);

  sessionStorage.setItem(verifierKey, verifier);
  sessionStorage.setItem(stateKey, response.state);
  location.assign(response.authorize_url);
};

export const finishLogin = async (code: string, state: string): Promise<void> => {
  const verifier = sessionStorage.getItem(verifierKey);
  const expectedState = sessionStorage.getItem(stateKey);
  sessionStorage.removeItem(verifierKey);
  sessionStorage.removeItem(stateKey);

  if (!verifier || !expectedState) throw new Error("missing PKCE state; restart the sign-in flow");
  if (state !== expectedState) throw new Error("state mismatch");

  const config = await authConfig();
  const idToken = await redeemCode(config, code, verifier);
  const session = await completeLogin(state, idToken);
  showSession(session.user.email, session.expires_at);
  setStatus(`Signed in as ${session.user.display_name}.`);
  history.replaceState(null, "", "/portal");
};

const boot = async (): Promise<void> => {
  const session = await currentSession();
  if (session) {
    showSession(session.user.email, session.expires_at);
    setStatus(`Signed in as ${session.user.display_name}.`);
  } else {
    setStatus("No active session.");
  }

  const button = queryElement<HTMLButtonElement>("#sign-in");
  if (button) {
    button.disabled = false;
    button.addEventListener("click", () => {
      beginLogin().catch((error: unknown) => setStatus(String(error), "error"));
    });
  }
};

export const handlePageLoad = async (): Promise<void> => {
  const params = new URLSearchParams(location.search);
  if (location.pathname === "/portal/auth/callback" && params.get("code") && params.get("state")) {
    await finishLogin(params.get("code") ?? "", params.get("state") ?? "");
  }
  await boot();
};

if (typeof document !== "undefined") {
  handlePageLoad().catch((error: unknown) => setStatus(String(error), "error"));
}
