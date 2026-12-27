import { once } from "node:events";
import { check, isRecord } from "../assert.ts";
import type { E2eStack } from "../stack.ts";
import { pollUntil } from "../poll.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";
import {
  attemptSignIn,
  expectSessionCookie,
  mutate,
  parseJsonRecord,
  pathnameOf,
  sessionAuth,
  signIn,
  type BrowserSession,
} from "./session.ts";

const LOGOUT_RESPONSE_MS = 30_000;
const SOCKET_TIMEOUT_MS = 10_000;

async function expectSignOut(stack: E2eStack, session: BrowserSession): Promise<void> {
  await session.page.getByRole("button", { name: /, account menu$/ }).click();
  const grant = await mutate(session, stack, "/portal/api/ws-grant", {});
  const token = grant.body["token"];
  check(grant.status === 201 && typeof token === "string" && token !== "", `could not mint ${session.name}'s logout WebSocket grant`);

  // Logout navigates the browser document. Observe the same session from a separate
  // connection so only Control, not navigation or SPA cleanup, can close it.
  const url = new URL("/socket/websocket", stack.origin);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  url.search = new URLSearchParams({ vsn: "2.0.0", token }).toString();
  const socket = new WebSocket(url);
  try {
    const readiness = AbortSignal.timeout(SOCKET_TIMEOUT_MS);
    await once(socket, "open", { signal: readiness });
    // A reply proves Phoenix has initialized the transport and subscribed to revocation.
    const ready = once(socket, "message", { signal: readiness });
    socket.send(JSON.stringify([null, "logout", "phoenix", "heartbeat", {}]));
    const [reply]: MessageEvent<string>[] = await ready;
    const frame: unknown = JSON.parse(reply.data);
    check(
      Array.isArray(frame) && frame[1] === "logout" && frame[2] === "phoenix" && frame[3] === "phx_reply" &&
        isRecord(frame[4]) && frame[4]["status"] === "ok",
      `${session.name}'s logout WebSocket did not acknowledge its heartbeat`,
    );

    check(socket.readyState === WebSocket.OPEN, `${session.name}'s logout WebSocket closed before sign out`);
    const [response, closeEvents] = await Promise.all([
      session.page.waitForResponse(
        (response) => response.request().method() === "POST" && pathnameOf(response.url()) === "/portal/api/logout",
        { timeout: LOGOUT_RESPONSE_MS },
      ),
      once(socket, "close", { signal: AbortSignal.timeout(SOCKET_TIMEOUT_MS) }).catch((cause: unknown) => {
        throw new Error(`timed out after ${SOCKET_TIMEOUT_MS}ms waiting for Control to close ${session.name}'s logout WebSocket`, { cause });
      }),
      session.page.getByRole("button", { name: "Sign out" }).click(),
    ]);
    check(response.status() === 204, `POST /portal/api/logout answered ${String(response.status())}, want 204`);
    const [closed]: CloseEvent[] = closeEvents;
    check(closed.wasClean, `${session.name}'s logout WebSocket closed without a clean handshake (code ${closed.code})`);
  } finally {
    socket.close();
  }
  await session.page.waitForURL((url) => url.pathname === "/portal/login", { timeout: LOGOUT_RESPONSE_MS });
  await expectSessionCookie(session, stack, false);

  const protoHeaders = { "x-symmetry-protocol-version": PROTOCOL_VERSION };
  const sessionResponse = await session.page.request.get(`${stack.origin}/portal/api/session`, { headers: protoHeaders });
  check(sessionResponse.status() === 401, `GET /portal/api/session after logout answered ${String(sessionResponse.status())}, want 401`);

  await session.page.goto(`${stack.origin}/portal/workrooms`);
  await session.page.waitForURL((url) => url.pathname === "/portal/login", { timeout: 30_000 });
}

async function board(session: BrowserSession, stack: E2eStack): Promise<{ readonly status: number; readonly body: Record<string, unknown> }> {
  const response = await session.page.request.get(`${stack.origin}/portal/api/board`, {
    headers: { "x-symmetry-protocol-version": PROTOCOL_VERSION },
  });
  return { status: response.status(), body: parseJsonRecord(await response.text()) };
}

/** J6: UI logout, `group_revalidation_required` redirect, and live instance revocation. */
export async function journeySessionLifecycle(
  stack: E2eStack,
  alice: BrowserSession,
  bob: BrowserSession,
): Promise<void> {
  await expectSignOut(stack, alice);

  await signIn(stack, alice, "alice");
  const aliceAuth = await sessionAuth(alice, stack);
  check(aliceAuth.userId !== "", "Alice's refreshed session has no user id");
  const accepted = await board(alice, stack);
  check(accepted.status === 200, `GET /portal/api/board after re-login answered ${String(accepted.status)}`);

  const bobAuth = await sessionAuth(bob, stack);
  await stack.backdateGroupVerification(bobAuth.userId);
  const staleSeconds = await stack.groupVerifiedAtSeconds(bobAuth.userId);
  check(Date.now() / 1000 - staleSeconds > 2 * 86_400, `Bob's backdated group_verified_at is only ${String(staleSeconds)}`);

  const stale = await board(bob, stack);
  check(stale.status === 403, `GET /portal/api/board with stale group verification answered ${String(stale.status)}, want 403`);
  check(stale.body["error"] === "group_revalidation_required", "the stale group verification was not rejected as group_revalidation_required");

  await bob.page.goto(`${stack.origin}/portal/workrooms`);
  await bob.page.waitForURL((url) => url.pathname === "/portal/login", { timeout: 30_000 });

  const relogin = await attemptSignIn(stack, bob, "bob");
  check(relogin.status === 201, `Bob's revalidation sign-in answered ${String(relogin.status)}: ${JSON.stringify(relogin.body)}`);
  await bob.page.waitForURL((url) => url.pathname === "/portal/workrooms", { timeout: 30_000 });
  const refreshed = await sessionAuth(bob, stack);
  check(refreshed.groupRevalidationRequired === false, "Bob's session still requires group revalidation after PKCE sign-in");
  const refreshedSeconds = await stack.groupVerifiedAtSeconds(bobAuth.userId);
  check(Date.now() / 1000 - refreshedSeconds < 300, `Bob's group_verified_at did not refresh (${String(refreshedSeconds)})`);
  const restored = await board(bob, stack);
  check(restored.status === 200, `GET /portal/api/board after Bob's re-login answered ${String(restored.status)}`);

  const instanceId = await stack.controlInstanceId();
  const instancesPage = alice.page;
  const instanceRow = instancesPage.locator("tr", { hasText: "e2e-daemon" });
  await instancesPage.goto(`${stack.origin}/portal/instances`);
  await instancesPage.locator('main[data-presence-status="live"]').waitFor();
  await instancesPage.getByText("1 online · 0 disconnected").waitFor();
  await instancesPage.getByText("Core · 1 online").waitFor();
  await instanceRow.getByRole("button", { name: /e2e-daemon \(online\)/ }).waitFor();
  const indicator = instanceRow.locator('span[aria-hidden="true"]').first();
  check((await indicator.getAttribute("class"))?.includes("bg-emerald") === true, "the live instance did not render as online");
  await instancesPage.evaluate(() => {
    Object.defineProperty(window, "__symmetryE2eInstancesOpen", { value: true, configurable: true });
  });

  const revoked = await mutate(alice, stack, `/api/v2/instances/${encodeURIComponent(instanceId)}/revoke`, {});
  check(revoked.status === 204, `POST /api/v2/instances/:id/revoke answered ${String(revoked.status)}: ${JSON.stringify(revoked.body)}`);

  // The open page must observe the Phoenix Presence leave without a reload or a fleet refetch.
  await instancesPage.getByText("Core · 0 online").waitFor({ timeout: 30_000 });
  await instancesPage.getByText("0 online · 1 disconnected").waitFor({ timeout: 30_000 });
  await pollUntil({
    what: "the open instances row to render the live presence drop",
    timeoutMs: 30_000,
    intervalMs: 100,
    probe: async () => ((await indicator.getAttribute("class"))?.includes("bg-ink-muted") === true ? true : null),
  });
  check(await instancesPage.evaluate(() => Object.hasOwn(window, "__symmetryE2eInstancesOpen")), "the instances page reloaded during revocation");

  await pollUntil({
    what: "the revoked instance row to carry revoked_at",
    timeoutMs: 15_000,
    intervalMs: 200,
    probe: async () => ((await stack.instanceRevoked(instanceId)) ? true : null),
  });

  await stack.startServe();
  const heartbeat = await stack.daemonExec(["symmetryd", "heartbeat"], { timeoutMs: 120_000 });
  const heartbeatOutput = `${heartbeat.stdout}\n${heartbeat.stderr}`;
  check(heartbeat.code !== 0, `symmetryd heartbeat still succeeded after revocation (exit ${String(heartbeat.code)}): ${heartbeatOutput.trim()}`);
  check(
    /revoked|credential|unauthorized|401/i.test(heartbeatOutput),
    `the revoked daemon heartbeat did not report a clean credential rejection: ${heartbeatOutput.trim()}`,
  );

  const fleetResponse = await alice.page.request.get(`${stack.origin}/portal/api/fleet`, {
    headers: { "x-symmetry-protocol-version": PROTOCOL_VERSION },
  });
  check(fleetResponse.ok(), `GET /portal/api/fleet answered ${String(fleetResponse.status())}`);
  const fleet = parseJsonRecord(await fleetResponse.text());
  const instances = fleet["instances"];
  check(Array.isArray(instances), "the fleet response has no instances array");
  check(
    !instances.some((entry) => isRecord(entry) && entry["instance_id"] === instanceId),
    "the revoked instance is still listed in the portal fleet",
  );

  await alice.page.goto(`${stack.origin}/portal/instances`);
  await alice.page.getByText("No enrolled instances yet.").waitFor();
  await alice.page.getByText("0 machines").waitFor();
  await alice.page.getByText("Core · 0 online").waitFor();
  await alice.page.getByText("0 online · 0 disconnected").waitFor();
}
