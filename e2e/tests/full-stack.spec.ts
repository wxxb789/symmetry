import { writeFileSync } from "node:fs";
import { chromium, type Browser } from "playwright";
import { assertUuid, check, isRecord } from "../assert.ts";
import { REPLY_MARKER, SYNTHETIC_SECRET } from "../config.ts";
import type { E2eStack, WorktreeRegistration } from "../stack.ts";
import { journeyDriverHandoff } from "./collaboration.spec.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";
import {
  ACTION_TIMEOUT_MS,
  attemptSignIn,
  closeSession,
  expectSessionCookie,
  expectSignInFailure,
  openSession,
  parseJsonRecord,
  watchLoginSessionPost,
  type BrowserSession,
} from "./session.ts";
import { journeySessionLifecycle } from "./session-lifecycle.spec.ts";
import { journeyTimelineAndRedaction } from "./timeline.spec.ts";

/**
 * Journeys J1-J6 for the zero-human full-stack E2E:
 *   J1 real PKCE sign-in and negative group policy over the production release,
 *   J2 real daemon device-code enrollment and live Phoenix Fleet Presence,
 *   J3 real Workroom creation, admitted turn, live approval, scrubbing, and diff projection,
 *   J4 two-browser driver handoff through the real `take_driver` CAS,
 *   J5 virtualized timeline scrolling, "Jump to latest", and live redaction in both browsers,
 *   J6 UI logout, group-revalidation redirect, and instance revocation.
 * Every assertion is grounded in the production contracts; nothing is stubbed in-process.
 */

async function journeyAuthAndPolicy(stack: E2eStack, browser: Browser, alice: BrowserSession, sessions: BrowserSession[]): Promise<void> {
  const carol = await openSession(stack, browser, "carol");
  sessions.push(carol);

  const legacy = await carol.context.request.post(`${stack.origin}/api/v1/runs`, { data: "not-json", headers: { "content-type": "application/json" } });
  check(legacy.status() === 410, `unauthenticated POST /api/v1/runs answered ${String(legacy.status())}, want 410`);
  check(parseJsonRecord(await legacy.text())["error"] === "protocol_retired", "/api/v1/runs did not answer protocol_retired");

  const carolAttempt = await attemptSignIn(stack, carol, "carol");
  await expectSignInFailure(carol, carolAttempt, 403, "group_required");
  await expectSessionCookie(carol, stack, false);

  const overage = await openSession(stack, browser, "overage");
  sessions.push(overage);
  const overageAttempt = await attemptSignIn(stack, overage, "overage");
  await expectSignInFailure(overage, overageAttempt, 403, "group_claim_unresolved");
  await expectSessionCookie(overage, stack, false);

  const captured = watchLoginSessionPost(alice.page);
  const aliceAttempt = await attemptSignIn(stack, alice, "alice");
  check(aliceAttempt.status === 201, `Alice's PKCE sign-in answered ${String(aliceAttempt.status)}: ${JSON.stringify(aliceAttempt.body)}`);
  await alice.page.waitForURL((url) => url.pathname === "/portal/workrooms", { timeout: ACTION_TIMEOUT_MS });
  await expectSessionCookie(alice, stack, true);
  const protoHeaders = { "x-symmetry-protocol-version": PROTOCOL_VERSION };
  const csrfPayload = parseJsonRecord(await (await alice.page.request.get(`${stack.origin}/portal/api/session`, { headers: protoHeaders })).text());
  check(typeof csrfPayload["csrf_token"] === "string" && csrfPayload["csrf_token"] !== "", "the portal session exposes no CSRF token");

  const replayRequest = await captured;
  check(replayRequest.cookie.includes("sym_login"), "the browser did not send the login-transaction cookie");
  const replay = await alice.page.request.post(`${stack.origin}/portal/api/auth/session`, {
    headers: { ...protoHeaders, "content-type": "application/json", cookie: replayRequest.cookie, origin: stack.origin },
    data: replayRequest.body,
  });
  check(replay.status() === 401, `replaying a consumed login transaction answered ${String(replay.status())}`);
  check(parseJsonRecord(await replay.text())["error"] === "login_transaction_consumed", "the consumed login transaction was not rejected as such");

  await stack.ensureDefaultProject();

  const missingCsrf = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { ...protoHeaders, origin: stack.origin },
    data: { title: "csrf missing" },
  });
  check(missingCsrf.status() === 403, `mutating without x-symmetry-csrf answered ${String(missingCsrf.status())}, want 403`);
  check(parseJsonRecord(await missingCsrf.text())["error"] === "origin_or_csrf_rejected", "missing CSRF was not rejected as origin_or_csrf_rejected");

  const wrongOrigin = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { ...protoHeaders, origin: "http://attacker.invalid", "x-symmetry-csrf": String(csrfPayload["csrf_token"]) },
    data: { title: "wrong origin" },
  });
  check(wrongOrigin.status() === 403, `mutating from a foreign origin answered ${String(wrongOrigin.status())}, want 403`);

  const accepted = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { ...protoHeaders, origin: stack.origin, "x-symmetry-csrf": String(csrfPayload["csrf_token"]) },
    data: { title: "CSRF-bound mutation" },
  });
  check(accepted.status() === 201, `a CSRF-bound mutation answered ${String(accepted.status())}, want 201`);
}

async function journeyEnrollmentAndPresence(stack: E2eStack, alice: BrowserSession): Promise<WorktreeRegistration> {
  const enrollment = await stack.enrollDaemon("alice");
  check(enrollment.stdout.includes("Enrolled instance"), `symmetryd enroll did not print the enrolled instance: ${enrollment.stdout.trim()}`);
  await stack.startServe();
  const registration = await stack.registerWorktree();

  await alice.page.goto(`${stack.origin}/portal/instances`);
  await alice.page.getByText("Core · 1 online").waitFor();
  await alice.page.getByText("1 online · 0 disconnected").waitFor();
  await alice.page.getByRole("button", { name: /e2e-daemon \(online\)/ }).waitFor();
  return registration;
}

async function journeyWorkroomTurn(stack: E2eStack, alice: BrowserSession, registration: WorktreeRegistration): Promise<string> {
  const page = alice.page;
  await page.goto(`${stack.origin}/portal/workrooms`);
  await page.getByRole("button", { name: "New Task" }).click();
  await page.getByLabel("Title").fill("Zero-human E2E workroom");
  await page.getByRole("button", { name: "Create & Open Workroom" }).click();
  await page.waitForURL((url) => url.pathname.startsWith("/portal/workrooms/"), { timeout: ACTION_TIMEOUT_MS });
  const workroomId = assertUuid(page.url().split("/").pop() ?? "", "workroom_id");

  const composer = page.locator('textarea[id^="composer-"]');
  await composer.fill("Run the deterministic approval turn.");
  await page.getByRole("button", { name: /Send/ }).click();
  const timeline = page.getByRole("log", { name: "Workroom timeline" });
  await timeline.getByText("Run the deterministic approval turn.").waitFor();

  const instanceId = await stack.controlInstanceId();
  await page.getByRole("button", { name: "Bind Worktree" }).click();
  await page.getByLabel("Enrolled instance", { exact: true }).selectOption(instanceId);
  await page.getByLabel("Registered worktree", { exact: true }).selectOption(registration.localWorktreeId);
  await page.getByRole("button", { name: "Bind Selected Worktree" }).click();
  await page.getByText("Host worktree").waitFor({ timeout: ACTION_TIMEOUT_MS });
  await page.getByText("e2e-daemon").first().waitFor({ timeout: ACTION_TIMEOUT_MS });
  await page.getByText("/srv/e2e/repo").first().waitFor({ timeout: ACTION_TIMEOUT_MS });
  await page.getByRole("button", { name: "Bind Worktree" }).waitFor({ state: "hidden", timeout: ACTION_TIMEOUT_MS });

  const admit = stack.admitWorkroom(workroomId);

  await page.getByRole("tab", { name: /Participants/ }).click();
  await page.getByRole("button", { name: "Approve Tool" }).click({ timeout: 90_000 });
  await timeline.getByText(REPLY_MARKER).waitFor({ timeout: 90_000 });

  await page.getByRole("tab", { name: /^Diff/ }).click();
  await page.getByText("app.txt", { exact: true }).first().waitFor();
  await page.getByText("updated by fake agent").waitFor();

  const dom = await page.content();
  check(!dom.includes(SYNTHETIC_SECRET), "the synthetic credential reached the browser DOM");

  // Preview and Diff can arrive before the durable Hold and End are acknowledged.
  const admitted = await admit.wait();
  check(admitted.code === 0, `symmetryd workroom admit exited ${String(admitted.code)}: ${admitted.stderr.trim()}`);
  let settlement: Record<string, unknown>;
  try {
    settlement = parseJsonRecord(admitted.stdout);
  } catch (cause) {
    throw new Error(`workroom admit did not print a JSON turn summary: ${admitted.stdout.trim()}`, { cause });
  }
  const runId = settlement["run_id"];
  const turnId = settlement["turn_id"];
  check(typeof runId === "string" && typeof turnId === "string", `workroom admit printed no run/turn identity: ${admitted.stdout.trim()}`);
  // Approval appends room events beyond the seed's observed cut. It does not settle a steer.
  check(settlement["held"] === true, `the approval turn did not settle as a Held Draft: ${admitted.stdout.trim()}`);

  const eventsResponse = await page.request.get(`${stack.origin}/api/v2/workrooms/${workroomId}/events?limit=500`, {
    headers: { "x-symmetry-protocol-version": PROTOCOL_VERSION },
  });
  check(eventsResponse.ok(), `room events API answered ${String(eventsResponse.status())}`);
  const events = await eventsResponse.text();
  check(!events.includes(SYNTHETIC_SECRET), "the synthetic credential reached Control's room event API");
  const roomEvents = parseJsonRecord(events)["events"];
  check(Array.isArray(roomEvents), "the room event log has no events array");
  check(roomEvents.some((event: unknown) => isRecord(event) && event["kind"] === "held_draft" &&
    event["source_run_id"] === runId && event["source_turn_id"] === turnId &&
    isRecord(event["payload"]) && typeof event["payload"]["body"] === "string" &&
    event["payload"]["body"].includes(REPLY_MARKER)), "the settled Held Draft reply is missing from the room event log");
  return workroomId;
}

async function saveFailureArtifacts(stack: E2eStack, sessions: readonly BrowserSession[]): Promise<void> {
  for (const session of sessions) {
    const stamp = new Date().toISOString().replaceAll(":", "-");
    await session.context.tracing.stop({ path: stack.artifactPath(`${stamp}-${session.name}-trace.zip`) }).catch(() => undefined);
    await session.page.screenshot({ path: stack.artifactPath(`${stamp}-${session.name}.png`), fullPage: true }).catch(() => undefined);
    const dom = await session.page.content().catch(() => null);
    if (dom !== null) writeFileSync(stack.artifactPath(`${stamp}-${session.name}.html`), dom);
  }
}

export async function runFullStackJourneys(stack: E2eStack): Promise<void> {
  const browser = await chromium.launch({ headless: true });
  const sessions: BrowserSession[] = [];
  const phase = (label: string): number => {
    process.stdout.write(`[e2e] ${label}\n`);
    return Date.now();
  };
  try {
    const alice = await openSession(stack, browser, "alice");
    sessions.push(alice);

    const j1 = phase("J1 real PKCE sign-in, group policy, CSRF and retired API surface");
    await journeyAuthAndPolicy(stack, browser, alice, sessions);
    process.stdout.write(`[e2e] J1 done in ${String(Date.now() - j1)}ms\n`);

    const j2 = phase("J2 real device-code enrollment and live Fleet Presence");
    const registration = await journeyEnrollmentAndPresence(stack, alice);
    process.stdout.write(`[e2e] J2 done in ${String(Date.now() - j2)}ms\n`);

    const j3 = phase("J3 Workroom turn, live approval, scrubbing, and diff projection");
    const workroomId = await journeyWorkroomTurn(stack, alice, registration);
    process.stdout.write(`[e2e] J3 done in ${String(Date.now() - j3)}ms\n`);

    const j4 = phase("J4 two-browser driver handoff through the real take_driver CAS");
    const collaboration = await journeyDriverHandoff(stack, browser, alice, sessions, workroomId);
    process.stdout.write(`[e2e] J4 done in ${String(Date.now() - j4)}ms\n`);

    const j5 = phase("J5 virtualized timeline scroll, Jump to latest, and live redaction");
    await journeyTimelineAndRedaction(stack, alice, collaboration.bob, workroomId);
    process.stdout.write(`[e2e] J5 done in ${String(Date.now() - j5)}ms\n`);

    const j6 = phase("J6 UI logout, group-revalidation redirect, and instance revocation");
    await journeySessionLifecycle(stack, alice, collaboration.bob);
    process.stdout.write(`[e2e] J6 done in ${String(Date.now() - j6)}ms\n`);
  } catch (error) {
    await saveFailureArtifacts(stack, sessions);
    throw error;
  } finally {
    for (const session of sessions) await closeSession(session);
    await browser.close().catch(() => undefined);
  }
}
