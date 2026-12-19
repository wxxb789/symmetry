import type { Page } from "playwright";
import { check } from "../assert.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";

/**
 * Posts real `post_message` commands over the browser's own authenticated Phoenix channel.
 *
 * The helper runs inside the signed-in page so it uses the same session cookie, CSRF token,
 * `/portal/api/ws-grant` grant and `workroom:<id>` topic the Solid shell uses. `[discuss]` bodies
 * are the product's own no-target path, so seeding history never queues an agent run.
 */
export async function postMessagesOverChannel(page: Page, workroomId: string, bodies: readonly string[]): Promise<number[]> {
  check(bodies.length > 0, "the channel seed needs at least one message body");
  const raw: unknown = await page.evaluate(
    async (input) => {
      const isRecordValue = (value: unknown): value is Record<string, unknown> =>
        typeof value === "object" && value !== null && !Array.isArray(value);
      const deadline = Date.now() + 240_000;

      const sessionResponse = await fetch("/portal/api/session", {
        headers: { accept: "application/json", "x-symmetry-protocol-version": input.protocolVersion },
      });
      if (!sessionResponse.ok) throw new Error(`GET /portal/api/session answered ${sessionResponse.status}`);
      const session: unknown = await sessionResponse.json();
      const csrf = isRecordValue(session) ? session["csrf_token"] : undefined;
      if (typeof csrf !== "string" || csrf === "") throw new Error("the portal session exposes no CSRF token");

      const grantResponse = await fetch("/portal/api/ws-grant", {
        method: "POST",
        headers: { accept: "application/json", "x-symmetry-csrf": csrf, "x-symmetry-protocol-version": input.protocolVersion },
      });
      if (grantResponse.status !== 201) throw new Error(`POST /portal/api/ws-grant answered ${grantResponse.status}: ${await grantResponse.text()}`);
      const grant: unknown = await grantResponse.json();
      const token = isRecordValue(grant) ? grant["token"] : undefined;
      if (typeof token !== "string" || token === "") throw new Error("the ws grant carries no token");

      const scheme = location.protocol === "https:" ? "wss:" : "ws:";
      const socket = new WebSocket(
        `${scheme}//${location.host}/socket/websocket?vsn=2.0.0&token=${encodeURIComponent(token)}`,
      );
      const topic = `workroom:${input.workroomId}`;
      const waiters = new Map<string, (payload: Record<string, unknown>) => void>();
      let nextRef = 1;

      socket.onmessage = (event: MessageEvent<unknown>) => {
        if (typeof event.data !== "string") return;
        const frame: unknown = JSON.parse(event.data);
        if (!Array.isArray(frame) || frame.length !== 5) return;
        const ref = frame[1];
        const name = frame[3];
        const payload = frame[4];
        if (name !== "phx_reply" || typeof ref !== "string" || !isRecordValue(payload)) return;
        const waiter = waiters.get(ref);
        if (waiter === undefined) return;
        waiters.delete(ref);
        waiter(payload);
      };

      const replyFor = (ref: string, label: string): Promise<Record<string, unknown>> => {
        const { promise, resolve, reject } = Promise.withResolvers<Record<string, unknown>>();
        const budget = deadline - Date.now();
        if (budget <= 0) {
          reject(new Error(`deadline exceeded before ${label}`));
          return promise;
        }
        const timer = setTimeout(() => {
          waiters.delete(ref);
          reject(new Error(`timed out waiting for ${label}`));
        }, Math.min(budget, 30_000));
        waiters.set(ref, (payload) => {
          clearTimeout(timer);
          if (payload["status"] !== "ok") reject(new Error(`${label} failed: ${JSON.stringify(payload)}`));
          else resolve(payload);
        });
        return promise;
      };

      const send = (event: string, payload: Record<string, unknown>): Promise<Record<string, unknown>> => {
        const ref = String(nextRef);
        nextRef += 1;
        const reply = replyFor(ref, `${event} ref ${ref}`);
        socket.send(JSON.stringify([null, ref, topic, event, payload]));
        return reply;
      };

      try {
        const { promise: opened, resolve: onOpen, reject: onOpenFailure } = Promise.withResolvers<void>();
        const openTimer = setTimeout(() => onOpenFailure(new Error("the workroom websocket did not open")), 30_000);
        socket.onopen = () => {
          clearTimeout(openTimer);
          onOpen();
        };
        socket.onerror = () => {
          clearTimeout(openTimer);
          onOpenFailure(new Error("the workroom websocket failed before opening"));
        };
        await opened;
        await send("phx_join", { protocol_version: input.protocolVersion, after_seq: 0, redaction_version: 0 });

        const seqs: number[] = [];
        for (const [index, body] of input.bodies.entries()) {
          const reply = await send("post_message", { body, client_msg_id: crypto.randomUUID() });
          const response = reply["response"];
          const seq = isRecordValue(response) ? response["seq"] : undefined;
          if (typeof seq !== "number" || !Number.isInteger(seq) || seq < 1) {
            throw new Error(`post_message ${index} returned no seq: ${JSON.stringify(reply)}`);
          }
          seqs.push(seq);
        }
        return seqs;
      } finally {
        socket.close();
      }
    },
    { workroomId, bodies: [...bodies], protocolVersion: PROTOCOL_VERSION },
  );
  check(Array.isArray(raw), "the workroom channel seed returned a non-array result");
  const seqs = raw.filter((value): value is number => typeof value === "number" && Number.isInteger(value));
  check(seqs.length === bodies.length, `the workroom channel seed posted ${String(seqs.length)} of ${String(bodies.length)} messages`);
  return seqs;
}
