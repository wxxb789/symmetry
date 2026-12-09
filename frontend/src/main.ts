import { authConfig, completeLogin, currentSession, redeemCode, startLogin } from "./api";
import { codeChallengeFor, createCodeVerifier } from "./pkce";

const verifierKey = "symmetry.pkce.verifier";
const stateKey = "symmetry.pkce.state";

const status = document.querySelector<HTMLParagraphElement>("#status");
const button = document.querySelector<HTMLButtonElement>("#sign-in");
const sessionSection = document.querySelector<HTMLElement>("#session");
const sessionEmail = document.querySelector<HTMLElement>("#session-email");
const sessionExpires = document.querySelector<HTMLElement>("#session-expires");

const setStatus = (message: string, state?: "error"): void => {
  if (!status) return;
  status.textContent = message;
  if (state) status.dataset["state"] = state;
  else delete status.dataset["state"];
};

const showSession = (email: string, expires: string): void => {
  if (sessionSection) sessionSection.hidden = false;
  if (sessionEmail) sessionEmail.textContent = email;
  if (sessionExpires) sessionExpires.textContent = new Date(expires).toLocaleString();
};

const beginLogin = async (): Promise<void> => {
  const config = await authConfig();
  const verifier = createCodeVerifier();
  const challenge = await codeChallengeFor(verifier);
  const response = await startLogin(challenge, location.pathname);

  sessionStorage.setItem(verifierKey, verifier);
  sessionStorage.setItem(stateKey, response.state);
  location.assign(response.authorize_url);
};

const finishLogin = async (code: string, state: string): Promise<void> => {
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

  if (button) {
    button.disabled = false;
    button.addEventListener("click", () => {
      beginLogin().catch((error: unknown) => setStatus(String(error), "error"));
    });
  }
};

const params = new URLSearchParams(location.search);
if (location.pathname === "/portal/auth/callback" && params.get("code") && params.get("state")) {
  finishLogin(params.get("code") ?? "", params.get("state") ?? "")
    .then(() => boot())
    .catch((error: unknown) => setStatus(String(error), "error"));
} else {
  boot().catch((error: unknown) => setStatus(String(error), "error"));
}
