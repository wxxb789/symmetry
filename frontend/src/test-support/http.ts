/** A route-table `fetch` stub. Vitest restores the real `fetch` before the next test. */
import { vi } from "vitest";

export interface HttpCall {
  readonly method: string;
  /** As requested: a same-origin path with its query, or an absolute URL. */
  readonly url: string;
  readonly headers: Headers;
  /** Parsed JSON, a form body as a plain object, or undefined. */
  readonly body: unknown;
  readonly credentials: RequestCredentials | undefined;
  readonly signal: AbortSignal | undefined;
}

/** A `Response` factory, or a value served as 200 JSON. Return a pending promise to hold the reply. */
export type Route = ((call: HttpCall) => Response | Promise<Response>) | object;

export const json = (body: unknown, status = 200): Response =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

function parseBody(body: RequestInit["body"]): unknown {
  if (typeof body === "string") return JSON.parse(body) as unknown;
  return body instanceof URLSearchParams ? Object.fromEntries(body) : undefined;
}

export interface FetchStub {
  readonly calls: HttpCall[];
  /** Adds or replaces a route. */
  readonly on: (key: string, route: Route) => void;
}

/**
 * Keys are `"METHOD url"`. A key without `?` matches any query; a key with it must match exactly.
 * An unrouted request answers 404. Aborting a held request rejects it like the platform does.
 */
export function stubFetch(routes: Record<string, Route> = {}): FetchStub {
  const table = new Map(Object.entries(routes));
  const calls: HttpCall[] = [];
  vi.stubGlobal("fetch", (input: string | URL, init: RequestInit = {}): Promise<Response> => {
    const call: HttpCall = {
      method: init.method ?? "GET",
      url: String(input),
      headers: new Headers(init.headers),
      body: parseBody(init.body),
      credentials: init.credentials,
      signal: init.signal ?? undefined,
    };
    calls.push(call);
    const route = table.get(`${call.method} ${call.url}`) ?? table.get(`${call.method} ${call.url.split("?")[0] ?? ""}`);
    const aborted = Promise.withResolvers<never>();
    const abort = (): void => aborted.reject(new DOMException("aborted", "AbortError"));
    if (call.signal?.aborted === true) abort();
    else call.signal?.addEventListener("abort", abort, { once: true });
    const reply =
      route === undefined
        ? json({ error: "not_found" }, 404)
        : typeof route === "function"
          ? (route as (call: HttpCall) => Response | Promise<Response>)(call)
          : json(route);
    return Promise.race([aborted.promise, Promise.resolve(reply)]);
  });
  return { calls, on: (key, route) => void table.set(key, route) };
}
