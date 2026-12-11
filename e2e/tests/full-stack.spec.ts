import { writeFileSync } from "node:fs";
import { chromium, type Browser, type BrowserContext, type Page } from "playwright";
import { assertUuid, check, isRecord } from "../assert.ts";
import { REPLY_MARKER, SYNTHETIC_SECRET } from "../config.ts";
import type { Persona } from "../mock-control.ts";
import type { E2eStack, WorktreeRegistration } from "../stack.ts";

/**
 * Journeys J1-J3 for the zero-human full-stack E2E:
 *   J1 real PKCE sign-in and negative group policy over the production release,
 *   J2 real daemon device-code enrollment and live Phoenix Fleet Presence,
 *   J3 real Workroom creation, admitted turn, live approval, scrubbing, and diff projection.
 * Every assertion is grounded in the production contracts; nothing is stubbed in-process.
 */

interface BrowserSession {
  readonly name: string;
  readonly context: BrowserContext;
  readonly page: Page;
}

interface LoginAttempt {
  readonly status: number;
  readonly body: Record<string, unknown>;
}

interface CapturedLoginRequest {
  readonly cookie: string;
  readonly body: string;
}

const ACTION_TIMEOUT_MS = 45_000;

function pathnameOf(url: string): string {
  return new URL(url).pathname;
}

function parseJsonRecord(text: string): Record<string, unknown> {
  const parsed: unknown = text === "" ? null : JSON.parse(text);
  return isRecord(parsed) ? parsed : {};
}

async function openSession(stack: E2eStack, browser: Browser, name: string): Promise<BrowserSession> {
  const context = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    ignoreHTTPSErrors: true,
    proxy: { server: stack.proxyServer },
  });
  const page = await context.newPage();
  page.setDefaultTimeout(ACTION_TIMEOUT_MS);
  await context.tracing.start({ screenshots: true, snapshots: true, sources: true });
  return { name, context, page };
}

async function attemptSignIn(stack: E2eStack, session: BrowserSession, persona: Persona): Promise<LoginAttempt> {
  await stack.mock.setPersona(persona);
  const sessionResponse = session.page.waitForResponse(
    (response) => response.request().method() === "POST" && pathnameOf(response.url()) === "/portal/api/auth/session",
    { timeout: ACTION_TIMEOUT_MS },
  );
  await session.page.goto(`${stack.origin}/portal/login`);
  await session.page.getByRole("button", { name: "Sign in with Microsoft" }).click();
  const response = await sessionResponse;
  return { status: response.status(), body: parseJsonRecord(await response.text()) };
}

function watchLoginSessionPost(page: Page): Promise<CapturedLoginRequest> {
  const { promise, resolve } = Promise.withResolvers<CapturedLoginRequest>();
  page.on("request", (request) => {
    if (request.method() !== "POST" || pathnameOf(request.url()) !== "/portal/api/auth/session") return;
    void request.allHeaders().then((headers) => resolve({ cookie: headers["cookie"] ?? "", body: request.postData() ?? "" }));
  });
  return promise;
}

async function expectSessionCookie(session: BrowserSession, stack: E2eStack, present: boolean): Promise<void> {
  const cookies = await session.context.cookies(stack.origin);
  const found = cookies.some((cookie) => cookie.name === "sym_sess");
  check(found === present, present ? "the portal session cookie sym_sess was not set" : "an unauthenticated context still holds sym_sess");
}

async function expectSignInFailure(session: BrowserSession, report: LoginAttempt, status: number, error: string): Promise<void> {
  check(report.status === status, `expected /portal/api/auth/session to answer ${String(status)}, got ${String(report.status)}: ${JSON.stringify(report.body)}`);
  check(report.body["error"] === error, `expected auth error ${error}, got ${JSON.stringify(report.body)}`);
  const alert = session.page.getByRole("alert");
  await alert.waitFor();
  const text = (await alert.textContent()) ?? "";
  check(text.includes("Sign-in failed"), `callback page did not report a failed sign-in: ${text}`);
}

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
  const csrfPayload = parseJsonRecord(await (await alice.page.request.get(`${stack.origin}/portal/api/session`)).text());
  check(typeof csrfPayload["csrf_token"] === "string" && csrfPayload["csrf_token"] !== "", "the portal session exposes no CSRF token");

  const replayRequest = await captured;
  check(replayRequest.cookie.includes("sym_login"), "the browser did not send the login-transaction cookie");
  const replay = await alice.page.request.post(`${stack.origin}/portal/api/auth/session`, {
    headers: { "content-type": "application/json", cookie: replayRequest.cookie, origin: stack.origin },
    data: replayRequest.body,
  });
  check(replay.status() === 401, `replaying a consumed login transaction answered ${String(replay.status())}`);
  check(parseJsonRecord(await replay.text())["error"] === "login_transaction_consumed", "the consumed login transaction was not rejected as such");

  await stack.ensureDefaultProject();

  const missingCsrf = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { origin: stack.origin },
    data: { title: "csrf missing" },
  });
  check(missingCsrf.status() === 403, `mutating without x-symmetry-csrf answered ${String(missingCsrf.status())}, want 403`);
  check(parseJsonRecord(await missingCsrf.text())["error"] === "origin_or_csrf_rejected", "missing CSRF was not rejected as origin_or_csrf_rejected");

  const wrongOrigin = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { origin: "http://attacker.invalid", "x-symmetry-csrf": String(csrfPayload["csrf_token"]) },
    data: { title: "wrong origin" },
  });
  check(wrongOrigin.status() === 403, `mutating from a foreign origin answered ${String(wrongOrigin.status())}, want 403`);

  const accepted = await alice.page.request.post(`${stack.origin}/portal/api/tasks`, {
    headers: { origin: stack.origin, "x-symmetry-csrf": String(csrfPayload["csrf_token"]) },
    data: { title: "CSRF-bound mutation" },
  });
  check(accepted.status() === 201, `a CSRF-bound mutation answered ${String(accepted.status())}, want 201`);
}

async function journeyEnrollmentAndPresence(stack: E2eStack, alice: BrowserSession): Promise<WorktreeRegistration> {
  const enrollment = await stack.enrollDaemon("alice");
  check(enrollment.stdout.includes("Enrolled instance"), `symmetryd enroll did not print the enrolled instance: ${enrollment.stdout.trim()}`);
  stack.startServe();
  const registration = await stack.registerWorktree();

  await alice.page.goto(`${stack.origin}/portal/instances`);
  await alice.page.getByText("Core · 1 online").waitFor();
  await alice.page.getByText("1 online · 0 disconnected").waitFor();
  await alice.page.getByRole("button", { name: /e2e-daemon \(online\)/ }).waitFor();
  return registration;
}

async function journeyWorkroomTurn(stack: E2eStack, alice: BrowserSession, registration: WorktreeRegistration): Promise<void> {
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

  await stack.bindTaskToWorktree(workroomId, registration);
  const admit = stack.admitWorkroom(workroomId);

  await page.getByRole("tab", { name: /Participants/ }).click();
  await page.getByRole("button", { name: "Approve Tool" }).click({ timeout: 90_000 });
  await timeline.getByText(REPLY_MARKER).waitFor({ timeout: 90_000 });

  await page.getByRole("tab", { name: /^Diff/ }).click();
  await page.getByText("app.txt", { exact: true }).first().waitFor();
  await page.getByText("updated by fake agent").waitFor();

  const dom = await page.content();
  check(!dom.includes(SYNTHETIC_SECRET), "the synthetic credential reached the browser DOM");
  const eventsResponse = await page.request.get(`${stack.origin}/api/v2/workrooms/${workroomId}/events?limit=500`);
  check(eventsResponse.ok(), `room events API answered ${String(eventsResponse.status())}`);
  const events = await eventsResponse.text();
  check(!events.includes(SYNTHETIC_SECRET), "the synthetic credential reached Control's room event API");
  check(events.includes(REPLY_MARKER), "the settled turn reply is missing from the room event log");

  const admitted = await admit.wait();
  check(admitted.code === 0, `symmetryd workroom admit exited ${String(admitted.code)}: ${admitted.stderr.trim()}`);
  check(admitted.stdout.includes("\"run_id\""), `workroom admit printed no turn summary: ${admitted.stdout.trim()}`);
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

async function closeSession(session: BrowserSession): Promise<void> {
  await session.context.tracing.stop().catch(() => undefined);
  await session.context.close().catch(() => undefined);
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
    await journeyWorkroomTurn(stack, alice, registration);
    process.stdout.write(`[e2e] J3 done in ${String(Date.now() - j3)}ms\n`);
  } catch (error) {
    await saveFailureArtifacts(stack, sessions);
    throw error;
  } finally {
    for (const session of sessions) await closeSession(session);
    await browser.close().catch(() => undefined);
  }
}
