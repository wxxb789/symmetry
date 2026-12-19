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

async function expectSignOut(stack: E2eStack, session: BrowserSession): Promise<void> {
  const active = session.sockets
    .filter((tracked) => tracked.lastFrameAt > 0)
    .sort((left, right) => right.lastFrameAt - left.lastFrameAt)[0];
  check(active !== undefined, `${session.name} had no active portal WebSocket before logout`);
  check(!active.socket.isClosed() && active.closedAt === null, `${session.name}'s most recent portal WebSocket was already closed`);

  const clickedAt = Date.now();
  const logout = session.page.waitForResponse(
    (response) => response.request().method() === "POST" && pathnameOf(response.url()) === "/portal/api/logout",
    { timeout: LOGOUT_RESPONSE_MS },
  );
  await session.page.getByRole("button", { name: /, account menu$/ }).click();
  await session.page.getByRole("button", { name: "Sign out" }).click();
  const response = await logout;
  check(response.status() === 204, `POST /portal/api/logout answered ${String(response.status())}, want 204`);
  await session.page.waitForURL((url) => url.pathname === "/portal/login", { timeout: LOGOUT_RESPONSE_MS });
  await expectSessionCookie(session, stack, false);

  await pollUntil({
    what: `${session.name}'s active portal WebSocket to close after logout`,
    timeoutMs: 10_000,
    intervalMs: 100,
    probe: async () => (active.socket.isClosed() || active.closedAt !== null ? true : null),
  });
  check((active.closedAt ?? Date.now()) - clickedAt < 10_000, `${session.name}'s active portal WebSocket did not close promptly`);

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
