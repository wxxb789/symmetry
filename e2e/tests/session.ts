import type { Browser, BrowserContext, Page, WebSocket } from "playwright";
import { check, isRecord } from "../assert.ts";
import type { Persona } from "../mock-control.ts";
import type { E2eStack } from "../stack.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";

/** Shared real-browser session helpers for the full-stack journeys. */

export const ACTION_TIMEOUT_MS = 45_000;

export interface BrowserSession {
  readonly name: string;
  readonly context: BrowserContext;
  readonly page: Page;
  /** Every WebSocket this page opened, so a journey can prove logout really drops the transport. */
  readonly sockets: TrackedSocket[];
}

/** One page WebSocket with the activity/close evidence logout needs. */
export interface TrackedSocket {
  readonly socket: WebSocket;
  lastFrameAt: number;
  closedAt: number | null;
}

export interface LoginAttempt {
  readonly status: number;
  readonly body: Record<string, unknown>;
}

export interface CapturedLoginRequest {
  readonly cookie: string;
  readonly body: string;
}

export interface SessionAuth {
  readonly userId: string;
  readonly displayName: string;
  readonly csrfToken: string;
  readonly expiresAt: string;
  readonly groupRevalidationRequired: boolean;
}

export interface RoomOverview {
  readonly taskId: string;
  readonly driverUserId: string | null;
  readonly driverRevision: number;
  readonly driverName: string | null;
}

export interface RoomEventView {
  readonly seq: number;
  readonly id: string;
  readonly kind: string;
  readonly payload: Record<string, unknown>;
}

export interface RoomEventsPage {
  readonly events: readonly RoomEventView[];
  readonly redactionVersion: number;
}

export function pathnameOf(url: string): string {
  return new URL(url).pathname;
}

export function parseJsonRecord(text: string): Record<string, unknown> {
  const parsed: unknown = text === "" ? null : JSON.parse(text);
  return isRecord(parsed) ? parsed : {};
}

export async function openSession(stack: E2eStack, browser: Browser, name: string): Promise<BrowserSession> {
  const context = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    ignoreHTTPSErrors: true,
    proxy: { server: stack.proxyServer },
  });
  const page = await context.newPage();
  page.setDefaultTimeout(ACTION_TIMEOUT_MS);
  const sockets: TrackedSocket[] = [];
  page.on("websocket", (socket) => {
    const tracked: TrackedSocket = { socket, lastFrameAt: 0, closedAt: null };
    socket.on("framereceived", () => {
      tracked.lastFrameAt = Date.now();
    });
    socket.on("close", () => {
      tracked.closedAt = Date.now();
    });
    sockets.push(tracked);
  });
  await context.tracing.start({ screenshots: true, snapshots: true, sources: true });
  return { name, context, page, sockets };
}

export async function attemptSignIn(stack: E2eStack, session: BrowserSession, persona: Persona): Promise<LoginAttempt> {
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

/** Signs a persona in through real PKCE and waits for the shell to land on the workrooms surface. */
export async function signIn(stack: E2eStack, session: BrowserSession, persona: Persona): Promise<LoginAttempt> {
  const attempt = await attemptSignIn(stack, session, persona);
  check(attempt.status === 201, `${session.name} PKCE sign-in answered ${String(attempt.status)}: ${JSON.stringify(attempt.body)}`);
  await session.page.waitForURL((url) => url.pathname === "/portal/workrooms", { timeout: ACTION_TIMEOUT_MS });
  return attempt;
}

export function watchLoginSessionPost(page: Page): Promise<CapturedLoginRequest> {
  const { promise, resolve } = Promise.withResolvers<CapturedLoginRequest>();
  page.on("request", (request) => {
    if (request.method() !== "POST" || pathnameOf(request.url()) !== "/portal/api/auth/session") return;
    void request.allHeaders().then((headers) => resolve({ cookie: headers["cookie"] ?? "", body: request.postData() ?? "" }));
  });
  return promise;
}

export async function expectSessionCookie(session: BrowserSession, stack: E2eStack, present: boolean): Promise<void> {
  const cookies = await session.context.cookies(stack.origin);
  const found = cookies.some((cookie) => cookie.name === "sym_sess");
  check(found === present, present ? "the portal session cookie sym_sess was not set" : "an unauthenticated context still holds sym_sess");
}

export async function expectSignInFailure(session: BrowserSession, report: LoginAttempt, status: number, error: string): Promise<void> {
  check(report.status === status, `expected /portal/api/auth/session to answer ${String(status)}, got ${String(report.status)}: ${JSON.stringify(report.body)}`);
  check(report.body["error"] === error, `expected auth error ${error}, got ${JSON.stringify(report.body)}`);
  const alert = session.page.getByRole("alert");
  await alert.waitFor();
  const text = (await alert.textContent()) ?? "";
  check(text.includes("Sign-in failed"), `callback page did not report a failed sign-in: ${text}`);
}

const PROTOCOL_HEADERS = { "x-symmetry-protocol-version": PROTOCOL_VERSION } as const;

/** Reads the live portal session (user id, display name and CSRF token) from the authenticated context. */
export async function sessionAuth(session: BrowserSession, stack: E2eStack): Promise<SessionAuth> {
  const response = await session.page.request.get(`${stack.origin}/portal/api/session`, { headers: PROTOCOL_HEADERS });
  check(response.ok(), `${session.name} GET /portal/api/session answered ${String(response.status())}`);
  const body = parseJsonRecord(await response.text());
  const user = body["user"];
  const csrfToken = body["csrf_token"];
  const expiresAt = body["expires_at"];
  check(isRecord(user) && typeof user["id"] === "string" && user["id"] !== "", "the portal session has no user id");
  check(typeof user["display_name"] === "string", "the portal session has no display name");
  check(typeof csrfToken === "string" && csrfToken !== "", "the portal session exposes no CSRF token");
  check(typeof expiresAt === "string" && expiresAt !== "", "the portal session exposes no expiry");
  return {
    userId: user["id"],
    displayName: user["display_name"],
    csrfToken,
    expiresAt,
    groupRevalidationRequired: body["group_revalidation_required"] === true,
  };
}

/** Authenticated same-origin mutation carrying the exact Origin and per-session CSRF token. */
export async function mutate(
  session: BrowserSession,
  stack: E2eStack,
  path: string,
  data: unknown,
): Promise<{ readonly status: number; readonly body: Record<string, unknown> }> {
  const auth = await sessionAuth(session, stack);
  const response = await session.page.request.post(`${stack.origin}${path}`, {
    headers: { ...PROTOCOL_HEADERS, origin: stack.origin, "x-symmetry-csrf": auth.csrfToken, "content-type": "application/json" },
    data,
  });
  return { status: response.status(), body: parseJsonRecord(await response.text()) };
}

export async function roomOverview(session: BrowserSession, stack: E2eStack, workroomId: string): Promise<RoomOverview> {
  const response = await session.page.request.get(`${stack.origin}/portal/api/workrooms/${encodeURIComponent(workroomId)}/overview`, {
    headers: PROTOCOL_HEADERS,
  });
  check(response.ok(), `GET /portal/api/workrooms/:id/overview answered ${String(response.status())}`);
  const body = parseJsonRecord(await response.text());
  const taskId = body["task_id"];
  const driverUserId = body["driver_user_id"];
  const driverRevision = body["driver_revision"];
  const driverName = body["driver_name"];
  check(typeof taskId === "string" && taskId !== "", "the workroom overview has no task_id");
  check(driverUserId === null || typeof driverUserId === "string", "the workroom overview has a malformed driver_user_id");
  check(typeof driverRevision === "number" && Number.isInteger(driverRevision), "the workroom overview has no integer driver_revision");
  return {
    taskId,
    driverUserId,
    driverRevision,
    driverName: typeof driverName === "string" ? driverName : null,
  };
}

function parseEvent(raw: unknown): RoomEventView {
  check(isRecord(raw), "room event is not an object");
  const seq = raw["seq"];
  const id = raw["id"];
  const kind = raw["kind"];
  check(typeof seq === "number" && Number.isInteger(seq) && seq >= 1, "room event has no integer seq");
  check(typeof id === "string" && id !== "", "room event has no id");
  check(typeof kind === "string" && kind !== "", "room event has no kind");
  return { seq, id, kind, payload: isRecord(raw["payload"]) ? raw["payload"] : {} };
}

/** Reads one durable events page and its redaction epoch through the real Control API. */
export async function fetchEvents(
  session: BrowserSession,
  stack: E2eStack,
  workroomId: string,
  query: { readonly after_seq?: number; readonly to_seq?: number; readonly limit?: number } = {},
): Promise<RoomEventsPage> {
  const url = new URL(`${stack.origin}/api/v2/workrooms/${encodeURIComponent(workroomId)}/events`);
  for (const [key, value] of Object.entries(query)) {
    if (typeof value === "number") url.searchParams.set(key, String(value));
  }
  const response = await session.page.request.get(url.href, { headers: PROTOCOL_HEADERS });
  check(response.ok(), `GET /api/v2/workrooms/:id/events answered ${String(response.status())}`);
  const body = parseJsonRecord(await response.text());
  const events = body["events"];
  const redactionVersion = body["redaction_version"];
  check(Array.isArray(events), "the events page has no events array");
  check(typeof redactionVersion === "number" && Number.isInteger(redactionVersion), "the events page has no integer redaction_version");
  return { events: events.map(parseEvent), redactionVersion };
}

export async function closeSession(session: BrowserSession): Promise<void> {
  await session.context.tracing.stop().catch(() => undefined);
  await session.context.close().catch(() => undefined);
}
